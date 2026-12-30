// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sobj "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8srtschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlrtzap "sigs.k8s.io/controller-runtime/pkg/log/zap"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	k8srtschemamocks "github.com/aws-controllers-k8s/runtime/mocks/apimachinery/pkg/runtime/schema"
	ctrlrtclientmock "github.com/aws-controllers-k8s/runtime/mocks/controller-runtime/pkg/client"
	ackmocks "github.com/aws-controllers-k8s/runtime/mocks/pkg/types"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	"github.com/aws-controllers-k8s/runtime/pkg/runtime/iamroleselector"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// isWithoutCancelContext checks if the context is a WithoutCancel context
// This provides more specific matching than mock.Anything
func isWithoutCancelContext(ctx interface{}) bool {
	ctxVal, ok := ctx.(context.Context)
	if !ok {
		return false
	}

	// Check the type name for WithoutCancel context
	typeName := fmt.Sprintf("%T", ctxVal)
	return strings.Contains(typeName, "withoutCancelCtx")
}

// withoutCancelContextMatcher returns a matcher for WithoutCancel contexts
var withoutCancelContextMatcher = mock.MatchedBy(isWithoutCancelContext)

// statusAfterCreateContextMatcher matches the context of the status patch
// right after Create, and of the read of the CR after it: it has the deadline
// of statusAfterCreateTimeout.
var statusAfterCreateContextMatcher = mock.MatchedBy(func(ctx context.Context) bool {
	_, ok := ctx.Deadline()
	return ok
})

func resourceMocks() (
	*ackmocks.AWSResource, // mocked resource
	*ctrlrtclientmock.Object, // mocked k8s controller-runtime RuntimeObject
	*k8sobj.Unstructured, // NON-mocked k8s apimachinery meta object
) {
	objKind := &k8srtschemamocks.ObjectKind{}
	objKind.On("GroupVersionKind").Return(
		k8srtschema.GroupVersionKind{
			Group:   "bookstore.services.k8s.aws",
			Kind:    "Book",
			Version: "v1alpha1",
		},
	)

	rtObj := &ctrlrtclientmock.Object{}
	rtObj.On("GetObjectKind").Return(objKind)
	rtObj.On("DeepCopyObject").Return(rtObj)

	metaObj := &k8sobj.Unstructured{}
	metaObj.SetAnnotations(map[string]string{})
	metaObj.SetNamespace("default")
	metaObj.SetName("mybook")
	metaObj.SetGeneration(int64(1))

	res := &ackmocks.AWSResource{}
	res.On("MetaObject").Return(metaObj)
	res.On("RuntimeObject").Return(rtObj)
	res.On("DeepCopy").Return(res)
	// DoNothing on SetStatus call. Accept any argument: updateResource calls
	// SetStatus(latest) on its copy of desired, so the argument is not always
	// the receiver.
	res.On("SetStatus", mock.Anything).Return()

	return res, rtObj, metaObj
}

func reconcilerMocks(
	rmf acktypes.AWSResourceManagerFactory,
) (
	acktypes.AWSResourceReconciler,
	*ctrlrtclientmock.Client,
	acktypes.ServiceControllerMetadata,
) {
	zapOptions := ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}
	fakeLogger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions))
	cfg := ackcfg.Config{
		FeatureGates: featuregate.FeatureGates{
			featuregate.ReadOnlyResources: {Enabled: true},
			featuregate.ResourceAdoption:  {Enabled: true},
		},
		ResourceTagKeys: []string{},
	}
	metrics := ackmetrics.NewMetrics("bookstore")

	sc := &ackmocks.ServiceController{}
	scmd := acktypes.ServiceControllerMetadata{}
	sc.On("GetMetadata").Return(scmd)
	kc := &ctrlrtclientmock.Client{}

	return NewReconcilerWithClient(
		sc, kc, rmf, fakeLogger, cfg, metrics, ackrtcache.Caches{}, &iamroleselector.Cache{},
	), kc, scmd
}

// acceptStatusPatches makes kc accept status patches, such as the one
// createResource sends right after Create, and returns the status writer.
func acceptStatusPatches(kc *ctrlrtclientmock.Client) *ctrlrtclientmock.SubResourceWriter {
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	return statusWriter
}

func managedResourceManagerFactoryMocks(
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) (
	*ackmocks.AWSResourceManagerFactory,
	*ackmocks.AWSResourceDescriptor,
) {
	return managerFactoryMocks(desired, latest, true)
}

func managerFactoryMocks(
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
	isManaged bool,
) (
	*ackmocks.AWSResourceManagerFactory,
	*ackmocks.AWSResourceDescriptor,
) {
	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(
		k8srtschema.GroupVersionKind{
			Group: "bookstore.services.k8s.aws",
			Kind:  "fakeBook",
		},
	)
	rd.On("EmptyRuntimeObject").Return(
		&fakeBook{},
	)
	rd.On("IsManaged", latest).Return(isManaged)

	rmf := &ackmocks.AWSResourceManagerFactory{}
	rmf.On("ResourceDescriptor").Return(rd)
	rmf.On("RequeueOnSuccessSeconds").Return(0)

	reg := NewRegistry()
	reg.RegisterResourceManagerFactory(rmf)
	return rmf, rd
}

func TestReconcilerCreate_BackoffRetries(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, ackerr.NotFound,
	).Once()
	rm.On("ReadOne", ctx, latest).Return(
		latest, ackerr.NotFound,
	).Times(4)
	rm.On("ReadOne", ctx, latest).Return(
		latest, nil,
	)
	rm.On("Create", ctx, desired).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	acceptStatusPatches(kc)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	// Use specific matcher for WithoutCancel context instead of mock.Anything
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertNumberOfCalls(t, "ReadOne", 6)
}

type awsError struct {
	smithy.APIError
}

func (err awsError) Error() string {
	return "mock error"
}

func TestReconcilerCreate_UnmanageResourceOnAWSErrors(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	desired, desiredRTObj, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, ackerr.NotFound,
	).Once()
	rm.On("Create", ctx, desired).Return(
		latest, awsError{},
	)
	rm.On("IsSynced", ctx, latest).Return(false, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(false).Twice()
	rd.On("IsManaged", desired).Return(true)
	rd.On("MarkUnmanaged", desired)
	rd.On("MarkManaged", desired)
	rd.On("MarkUnmanaged", desired)
	rd.On("ResourceFromRuntimeObject", desiredRTObj).Return(desired)
	rd.On("Delta", desired, desired).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	// Use specific matcher for WithoutCancel context instead of mock.Anything
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	rm.AssertNumberOfCalls(t, "ReadOne", 1)
	rd.AssertCalled(t, "MarkUnmanaged", desired)
	rd.AssertCalled(t, "MarkManaged", desired)
}

// TestReconcilerCreate_KeepManagedOnPostCreateError is the counterpart to
// TestReconcilerCreate_UnmanageResourceOnAWSErrors: when the resource was
// created before the error occurred, the finalizer must be retained even though
// the error is an AWS API error, and the post-create ReadOne still runs.
// See https://github.com/aws-controllers-k8s/community/issues/2849.
func TestReconcilerCreate_KeepManagedOnPostCreateError(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	desired, desiredRTObj, _ := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	// What a resource manager returns when a call after the create itself fails.
	postCreateErr := ackerr.WrapPostCreateError(awsError{})
	require.True(ackerr.IsPostCreateError(postCreateErr))

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, ackerr.NotFound,
	).Once()
	rm.On("Create", ctx, desired).Return(
		latest, postCreateErr,
	)
	rm.On("ReadOne", ctx, latest).Return(latest, nil)
	rm.On("IsSynced", ctx, latest).Return(false, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(false).Twice()
	rd.On("IsManaged", desired).Return(true)
	rd.On("MarkUnmanaged", desired)
	rd.On("MarkManaged", desired)
	rd.On("ResourceFromRuntimeObject", desiredRTObj).Return(desired)
	rd.On("Delta", desired, desired).Return(ackcompare.NewDelta())
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	acceptStatusPatches(kc)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	_, err := r.Sync(ctx, rm, desired)

	// The error is still surfaced, so the reconciliation is requeued.
	require.NotNil(err)
	require.True(ackerr.IsPostCreateError(err))
	// Once to find nothing exists, once to read back what Create made.
	rm.AssertNumberOfCalls(t, "ReadOne", 2)
	rm.AssertCalled(t, "ReadOne", ctx, latest)
	rd.AssertCalled(t, "MarkManaged", desired)
	rd.AssertNotCalled(t, "MarkUnmanaged", desired)
}

// TestReconcilerCreate_PostCreateErrorFinishesCreate pins what createResource
// still does after a post-create error, before returning it: read the resource
// back, take the observed status, and patch the spec and metadata the Create
// response produced.
//
// Returning straight away would skip the spec patch, and HandleReconcileError
// patches only the status, so values the Create response set in the spec --
// AWS-assigned defaults, for instance -- would not be persisted.
func TestReconcilerCreate_PostCreateErrorFinishesCreate(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	desired, desiredRTObj, _ := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	created, createdRTObj, _ := resourceMocks()
	observed, _, _ := resourceMocks()

	postCreateErr := ackerr.WrapPostCreateError(awsError{})

	rm := &ackmocks.AWSResourceManager{}
	rm.On("Create", ctx, desired).Return(created, postCreateErr)
	rm.On("ReadOne", ctx, created).Return(observed, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	rmf, rd := managedResourceManagerFactoryMocks(desired, created)
	// Already managed, so createResource goes straight to rm.Create.
	rd.On("IsManaged", mock.Anything).Return(true)
	// The Create response set a spec field the user left unset.
	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", nil, "aws-default")
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	statusWriter := acceptStatusPatches(kc)
	kc.On("Patch", withoutCancelContextMatcher, createdRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	out, err := rr.createResource(ctx, rm, desired, desired)

	require.Same(postCreateErr, err,
		"the post-create error must be returned once the create is finished")
	require.Same(acktypes.AWSResource(created), out)

	// The resource exists in AWS: its status is patched right after Create.
	// (The mocks' DeepCopy returns the same object, so the patched object is
	// desired's.)
	statusWriter.AssertCalled(t, "Patch", statusAfterCreateContextMatcher, desiredRTObj,
		mock.AnythingOfType("*client.mergeFromPatch"))
	desired.AssertCalled(t, "SetStatus", created)
	rm.AssertCalled(t, "ReadOne", ctx, created)
	created.AssertCalled(t, "SetStatus", observed)
	// The spec and metadata from the Create response are patched.
	kc.AssertCalled(t, "Patch", withoutCancelContextMatcher, createdRTObj,
		mock.AnythingOfType("*client.mergeFromPatch"))
	rd.AssertNotCalled(t, "MarkUnmanaged", mock.Anything)
}

// createRecorder runs createResource for a managed resource whose Create
// succeeds, and records the order of Create, the status patches, the reads of
// the CR from the API server, which fail, and ReadOne. statusPatch returns the
// result of each status patch in turn.
func createRecorder(t *testing.T, statusPatch ...error) ([]string, error) {
	t.Helper()
	ctx := context.TODO()

	desired, desiredRTObj, _ := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	// A failed patch is logged with the object's key.
	desiredRTObj.On("GetNamespace").Return("default")
	desiredRTObj.On("GetName").Return("mybook")
	created, _, _ := resourceMocks()
	observed, _, _ := resourceMocks()

	var calls []string
	record := func(call string) func(mock.Arguments) {
		return func(mock.Arguments) { calls = append(calls, call) }
	}
	rm := &ackmocks.AWSResourceManager{}
	rm.On("Create", ctx, desired).Return(created, nil).Run(record("Create"))
	rm.On("ReadOne", ctx, created).Return(observed, nil).Run(record("ReadOne"))
	rm.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	rmf, rd := managedResourceManagerFactoryMocks(desired, created)
	// Already managed, so createResource goes straight to rm.Create.
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())
	// The status that the reconcile falls back to when the read fails.
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)

	r, kc, _ := reconcilerMocks(rmf)
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	for _, err := range statusPatch {
		// The mocks' DeepCopy returns the same object, so the patched object
		// is desired's.
		statusWriter.On("Patch", statusAfterCreateContextMatcher, desiredRTObj,
			mock.AnythingOfType("*client.mergeFromPatch"),
		).Return(err).Run(record("status patch")).Once()
	}
	rr, ok := r.(*resourceReconciler)
	require.True(t, ok)
	apiReader := &ctrlrtclientmock.Reader{}
	apiReader.On("Get", statusAfterCreateContextMatcher, mock.Anything, mock.Anything).Return(
		apierrors.NewServiceUnavailable("etcdserver: leader changed"),
	).Run(record("read"))
	rr.apiReader = apiReader

	_, err := rr.createResource(ctx, rm, desired, desired)
	return calls, err
}

// statusResource is an AWSResource whose status, conditions included, lives
// in the status of its object, as for the generated resources, and whose
// DeepCopy and SetStatus copy, unlike the mocks'.
type statusResource struct{ *uResource }

func newStatusResource(status map[string]interface{}) statusResource {
	r := statusResource{newUResource(nil, map[string]interface{}{"name": "mybook"})}
	r.obj.SetNamespace("default")
	r.obj.SetName("mybook")
	r.obj.Object["status"] = status
	return r
}

func (r statusResource) Conditions() []*ackv1alpha1.Condition {
	raw, _, _ := k8sobj.NestedSlice(r.obj.Object, "status", "conditions")
	b, _ := json.Marshal(raw)
	var conditions []*ackv1alpha1.Condition
	_ = json.Unmarshal(b, &conditions)
	return conditions
}

func (r statusResource) ReplaceConditions(conditions []*ackv1alpha1.Condition) {
	b, _ := json.Marshal(conditions)
	var raw []interface{}
	_ = json.Unmarshal(b, &raw)
	_ = k8sobj.SetNestedSlice(r.obj.Object, raw, "status", "conditions")
}

func (r statusResource) SetStatus(from acktypes.AWSResource) {
	status, _ := from.(statusResource).obj.DeepCopy().Object["status"].(map[string]interface{})
	if status == nil {
		status = map[string]interface{}{}
	}
	r.obj.Object["status"] = status
}

func (r statusResource) DeepCopy() acktypes.AWSResource {
	return statusResource{&uResource{obj: r.obj.DeepCopy()}}
}

// Identifiers holds neither an account nor a region, so Reconcile uses the
// controller's.
func (r statusResource) Identifiers() acktypes.AWSResourceIdentifiers {
	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("OwnerAccountID").Return(nil)
	ids.On("Region").Return(nil)
	return ids
}

// reconcileRecreated runs Reconcile for a CR whose resource was deleted outside
// of ACK, and returns the status patches it sent and the CR as the API server
// stores it at the end.
//
// The CR's status still describes the old resource, as available and with a
// maintenance scheduled. ReadOne does not find it, Create reports the new one
// as pending, and ReadOne, right after, as available, the state the CR already
// had, with no maintenance. The resource has references, so
// Sync works on a copy of the CR, as for most generated resources.
//
// patchResult returns, for the status patch at index n, whether the API server
// applies it and the error the client sees. The first read of the CR, at the
// start of Reconcile, succeeds; later ones fail with readErr if it is not nil.
func reconcileRecreated(
	t *testing.T,
	patchResult func(n int) (applied bool, err error),
	readErr error,
) ([]map[string]interface{}, statusResource) {
	t.Helper()

	// The CR as the API server stores it.
	server := newStatusResource(map[string]interface{}{
		"id": "old", "state": "available", "maintenance": "scheduled",
	})
	server.ReplaceConditions([]*ackv1alpha1.Condition{
		{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue},
	})
	fromAWS := func(status map[string]interface{}) statusResource {
		r := statusResource{&uResource{obj: server.obj.DeepCopy()}}
		r.obj.Object["status"] = status
		return r
	}
	created := fromAWS(map[string]interface{}{"id": "new", "state": "pending"})
	// Conditions that Create set; the CR keeps those of the previous reconcile
	// until the end of this one.
	created.ReplaceConditions([]*ackv1alpha1.Condition{
		{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionFalse},
	})
	observed := fromAWS(map[string]interface{}{"id": "new", "state": "available"})

	reads := 0
	apiReader := &ctrlrtclientmock.Reader{}
	apiReader.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) error {
			reads++
			if reads > 1 && readErr != nil {
				return readErr
			}
			server.obj.DeepCopyInto(obj.(*k8sobj.Unstructured))
			return nil
		},
	)

	var patches []map[string]interface{}
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, obj client.Object, p client.Patch, _ ...client.SubResourcePatchOption) error {
			data, err := p.Data(obj)
			require.NoError(t, err)
			var patch map[string]interface{}
			require.NoError(t, json.Unmarshal(data, &patch))
			status, _ := patch["status"].(map[string]interface{})
			applied, err := patchResult(len(patches))
			patches = append(patches, status)
			if !applied {
				return err
			}
			// A JSON merge patch of the status, whose fields are all scalars
			// or lists here.
			for k, v := range status {
				if v == nil {
					delete(server.obj.Object["status"].(map[string]interface{}), k)
				} else {
					server.obj.Object["status"].(map[string]interface{})[k] = v
				}
			}
			return err
		},
	)
	kc := &ctrlrtclientmock.Client{}
	kc.On("Status").Return(statusWriter)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ client.Reader, r acktypes.AWSResource) acktypes.AWSResource {
			return r.DeepCopy()
		}, true, nil,
	)
	rm.On("EnsureTags", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rm.On("ReadOne", mock.Anything, mock.Anything).Return(nil, ackerr.NotFound).Once()
	rm.On("Create", mock.Anything, mock.Anything).Return(created, nil)
	rm.On("ReadOne", mock.Anything, mock.Anything).Return(observed, nil)
	rm.On("LateInitialize", mock.Anything, mock.Anything).Return(
		func(_ context.Context, r acktypes.AWSResource) acktypes.AWSResource { return r }, nil,
	)
	rm.On("IsSynced", mock.Anything, mock.Anything).Return(true, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "bookstore.services.k8s.aws", Kind: "Book", Version: "v1alpha1",
	})
	rd.On("EmptyRuntimeObject").Return(func() client.Object { return &k8sobj.Unstructured{} })
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(
		func(obj client.Object) acktypes.AWSResource {
			return statusResource{&uResource{obj: obj.(*k8sobj.Unstructured)}}
		},
	)
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())

	rmf := &ackmocks.AWSResourceManagerFactory{}
	rmf.On("ResourceDescriptor").Return(rd)
	rmf.On("RequeueOnSuccessSeconds").Return(0)
	rmf.On("ManagerFor", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Return(rm, nil)

	sc := &ackmocks.ServiceController{}
	sc.On("GetMetadata").Return(acktypes.ServiceControllerMetadata{})
	sc.On("NewAWSConfig", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything,
	).Return(aws.Config{}, nil)

	logger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}))
	r := NewReconcilerWithClient(
		sc, kc, rmf, logger, ackcfg.Config{}, ackmetrics.NewMetrics("bookstore"),
		ackrtcache.Caches{Namespaces: ackrtcache.NewNamespaceCache(logger, nil, nil)},
		iamroleselector.NewCache(logger),
	)
	rr, ok := r.(*resourceReconciler)
	require.True(t, ok)
	rr.apiReader = apiReader

	_, err := rr.Reconcile(context.TODO(), ctrlrt.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "mybook"},
	})
	require.NoError(t, err)
	return patches, server
}

// The CR must end up with what ReadOne reported, whatever came of the status
// patch right after Create: the status patch at the end of the reconcile is
// computed from the status that the API server holds by then, or, when that
// is not known, writes every field.
func TestReconcile_RecreatedResourceStatus(t *testing.T) {
	timeout := apierrors.NewTimeoutError("request did not complete within requested timeout", 0)
	// What client-go returns for a request cut at the deadline of its context.
	deadline := &url.Error{Op: "Patch", URL: "https://kubernetes/status", Err: context.DeadlineExceeded}
	readErr := apierrors.NewServiceUnavailable("etcdserver: leader changed")
	for _, tc := range []struct {
		name string
		// The result of the status patch right after Create; the one at the
		// end of the reconcile succeeds.
		applied bool
		err     error
		readErr error
		// Without the status that the API server holds, the status patch at
		// the end of the reconcile leaves a field that ReadOne no longer
		// returns as it was.
		keepsMaintenance bool
	}{
		{name: "patched", applied: true},
		{name: "applied, then a timeout", applied: true, err: timeout},
		{name: "applied, then a timeout, and the read fails", applied: true, err: timeout, readErr: readErr},
		{name: "not applied, then a timeout", err: timeout},
		{name: "not applied, then a timeout, and the read fails", err: timeout, readErr: readErr, keepsMaintenance: true},
		// The deadline has passed, so the read fails too.
		{name: "applied, then cut at the deadline", applied: true, err: deadline, readErr: readErr},
		{name: "not applied, then cut at the deadline", err: deadline, readErr: readErr, keepsMaintenance: true},
		{name: "rejected", err: apierrors.NewInvalid(
			schema.GroupKind{Kind: "Book"}, "mybook", nil,
		)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One attempt, so the error is the patch's outcome.
			defer func(b wait.Backoff) { statusAfterCreateBackoff = b }(statusAfterCreateBackoff)
			statusAfterCreateBackoff = wait.Backoff{Steps: 1}

			patches, server := reconcileRecreated(t, func(n int) (bool, error) {
				if n == 0 {
					return tc.applied, tc.err
				}
				return true, nil
			}, tc.readErr)

			require.Len(t, patches, 2)
			assert.Equal(t, map[string]interface{}{"id": "new", "state": "pending", "maintenance": nil}, patches[0],
				"the patch right after Create writes what Create returned, without conditions")
			status := server.obj.Object["status"].(map[string]interface{})
			assert.Equal(t, "new", status["id"])
			assert.Equal(t, "available", status["state"])
			if tc.keepsMaintenance {
				assert.Equal(t, "scheduled", status["maintenance"])
			} else {
				assert.NotContains(t, status, "maintenance")
			}
			synced := ackcondition.Synced(server)
			require.NotNil(t, synced)
			assert.Equal(t, corev1.ConditionTrue, synced.Status)
		})
	}
}

// deletableResource is a statusResource whose deletion follows the
// deletionTimestamp of its object.
type deletableResource struct{ statusResource }

func (r deletableResource) IsBeingDeleted() bool { return r.obj.GetDeletionTimestamp() != nil }

func (r deletableResource) DeepCopy() acktypes.AWSResource {
	return deletableResource{r.statusResource.DeepCopy().(statusResource)}
}

func (r deletableResource) SetStatus(from acktypes.AWSResource) {
	r.statusResource.SetStatus(from.(deletableResource).statusResource)
}

// unsavedStatusHarness runs Reconcile against a fake API server and a fake AWS
// for a managed CR whose resource ReadOne finds only by the ID in the status,
// like an IAM Policy by its ARN.
type unsavedStatusHarness struct {
	r   *resourceReconciler
	cr  *k8sobj.Unstructured // as the API server stores it; nil if it is gone
	ids []string             // the resources in AWS
	// The error of every status patch.
	patchErr error
	// Runs at the start of ReadOne, if set.
	onReadOne func()
	// The calls of the last reconcile.
	calls []string
}

func newUnsavedStatusHarness(t *testing.T) *unsavedStatusHarness {
	t.Helper()
	// One attempt right after Create, so the test does not wait.
	b := statusAfterCreateBackoff
	t.Cleanup(func() { statusAfterCreateBackoff = b })
	statusAfterCreateBackoff = wait.Backoff{Steps: 1}

	h := &unsavedStatusHarness{}
	h.newCR("uid-1")
	call := func(name string) { h.calls = append(h.calls, name) }
	withStatus := func(r acktypes.AWSResource, status map[string]interface{}) acktypes.AWSResource {
		out := r.DeepCopy().(deletableResource)
		out.obj.Object["status"] = status
		return out
	}
	idOf := func(r acktypes.AWSResource) string {
		id, _, _ := k8sobj.NestedString(r.(deletableResource).obj.Object, "status", "id")
		return id
	}

	apiReader := &ctrlrtclientmock.Reader{}
	apiReader.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) error {
			if h.cr == nil {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "books"}, "mybook")
			}
			h.cr.DeepCopyInto(obj.(*k8sobj.Unstructured))
			return nil
		},
	)
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, obj client.Object, p client.Patch, _ ...client.SubResourcePatchOption) error {
			call("status patch")
			if h.patchErr != nil {
				return h.patchErr
			}
			data, err := p.Data(obj)
			require.NoError(t, err)
			var patch struct{ Status map[string]interface{} }
			require.NoError(t, json.Unmarshal(data, &patch))
			// A JSON merge patch of the status, whose fields are all scalars
			// or lists here.
			for k, v := range patch.Status {
				if v == nil {
					k8sobj.RemoveNestedField(h.cr.Object, "status", k)
				} else {
					require.NoError(t, k8sobj.SetNestedField(h.cr.Object, v, "status", k))
				}
			}
			return nil
		},
	)
	kc := &ctrlrtclientmock.Client{}
	kc.On("Status").Return(statusWriter)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ client.Reader, r acktypes.AWSResource) acktypes.AWSResource {
			return r
		}, false, nil,
	)
	rm.On("EnsureTags", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rm.On("ReadOne", mock.Anything, mock.Anything).Return(
		func(_ context.Context, r acktypes.AWSResource) (acktypes.AWSResource, error) {
			call("ReadOne")
			if h.onReadOne != nil {
				h.onReadOne()
			}
			if id := idOf(r); slices.Contains(h.ids, id) {
				return withStatus(r, map[string]interface{}{"id": id, "state": "available"}), nil
			}
			return nil, ackerr.NotFound
		},
	)
	rm.On("Create", mock.Anything, mock.Anything).Return(
		func(_ context.Context, r acktypes.AWSResource) (acktypes.AWSResource, error) {
			call("Create")
			id := fmt.Sprintf("id-%d", len(h.ids)+1)
			h.ids = append(h.ids, id)
			return withStatus(r, map[string]interface{}{"id": id, "state": "pending"}), nil
		},
	)
	rm.On("Delete", mock.Anything, mock.Anything).Return(
		func(_ context.Context, r acktypes.AWSResource) (acktypes.AWSResource, error) {
			call("Delete")
			h.ids = slices.DeleteFunc(h.ids, func(id string) bool { return id == idOf(r) })
			return nil, nil
		},
	)
	rm.On("LateInitialize", mock.Anything, mock.Anything).Return(
		func(_ context.Context, r acktypes.AWSResource) acktypes.AWSResource { return r }, nil,
	)
	rm.On("IsSynced", mock.Anything, mock.Anything).Return(true, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "bookstore.services.k8s.aws", Kind: "Book", Version: "v1alpha1",
	})
	rd.On("EmptyRuntimeObject").Return(func() client.Object { return &k8sobj.Unstructured{} })
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(
		func(obj client.Object) acktypes.AWSResource {
			return deletableResource{statusResource{&uResource{obj: obj.(*k8sobj.Unstructured)}}}
		},
	)
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("MarkUnmanaged", mock.Anything).Return()
	rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())

	rmf := &ackmocks.AWSResourceManagerFactory{}
	rmf.On("ResourceDescriptor").Return(rd)
	rmf.On("RequeueOnSuccessSeconds").Return(0)
	rmf.On("ManagerFor", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Return(rm, nil)

	sc := &ackmocks.ServiceController{}
	sc.On("GetMetadata").Return(acktypes.ServiceControllerMetadata{})
	sc.On("NewAWSConfig", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything,
	).Return(aws.Config{}, nil)

	logger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}))
	r := NewReconcilerWithClient(
		sc, kc, rmf, logger, ackcfg.Config{DeletionPolicy: ackv1alpha1.DeletionPolicyDelete},
		ackmetrics.NewMetrics("bookstore"),
		ackrtcache.Caches{Namespaces: ackrtcache.NewNamespaceCache(logger, nil, nil)},
		iamroleselector.NewCache(logger),
	)
	rr, ok := r.(*resourceReconciler)
	require.True(t, ok)
	rr.apiReader = apiReader
	h.r = rr
	return h
}

// newCR stores a CR without a status, as if just created.
func (h *unsavedStatusHarness) newCR(uid types.UID) {
	h.cr = newStatusResource(map[string]interface{}{}).obj
	h.cr.SetUID(uid)
}

func (h *unsavedStatusHarness) reconcile() error {
	h.calls = nil
	_, err := h.r.Reconcile(context.TODO(), ctrlrt.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "mybook"},
	})
	return err
}

// storedID returns the ID in the status that the API server stores.
func (h *unsavedStatusHarness) storedID() string {
	id, _, _ := k8sobj.NestedString(h.cr.Object, "status", "id")
	return id
}

// No status patch of the reconcile that creates the resource succeeds. The
// reconciles after it make no AWS call until the API server has stored what
// Create returned, and then find the resource instead of creating another.
func TestReconcile_StatusOfCreatedIsSavedLater(t *testing.T) {
	h := newUnsavedStatusHarness(t)
	h.patchErr = apierrors.NewServiceUnavailable("etcdserver: request timed out")
	require.ErrorIs(t, h.reconcile(), h.patchErr, "the reconcile must be retried")
	assert.Equal(t, []string{"ReadOne", "Create", "status patch", "ReadOne", "status patch"}, h.calls)

	require.ErrorIs(t, h.reconcile(), h.patchErr)
	assert.Equal(t, []string{"status patch"}, h.calls)
	assert.Empty(t, h.storedID())

	h.patchErr = nil
	require.NoError(t, h.reconcile())
	assert.Equal(t, []string{"status patch", "ReadOne", "status patch"}, h.calls)
	assert.Equal(t, "id-1", h.storedID())
	assert.Equal(t, []string{"id-1"}, h.ids)

	// Nothing is left to save.
	require.NoError(t, h.reconcile())
	assert.Equal(t, "ReadOne", h.calls[0])
}

// The status patch at the end of the reconcile succeeds where the one right
// after Create failed: the next reconcile has nothing to save.
func TestReconcile_StatusOfCreatedIsSavedAtTheEnd(t *testing.T) {
	h := newUnsavedStatusHarness(t)
	h.patchErr = apierrors.NewServiceUnavailable("etcdserver: request timed out")
	readOnes := 0
	h.onReadOne = func() {
		if readOnes++; readOnes == 2 {
			h.patchErr = nil
		}
	}
	require.NoError(t, h.reconcile())
	assert.Equal(t, "id-1", h.storedID())
	require.NoError(t, h.reconcile())
	assert.Equal(t, "ReadOne", h.calls[0])
	assert.Equal(t, []string{"id-1"}, h.ids)
}

// A CR deleted before its status is stored still deletes the resource.
func TestReconcile_StatusOfCreatedIsSavedBeforeDelete(t *testing.T) {
	h := newUnsavedStatusHarness(t)
	h.patchErr = apierrors.NewServiceUnavailable("etcdserver: request timed out")
	require.Error(t, h.reconcile())
	require.Equal(t, []string{"id-1"}, h.ids)

	h.patchErr = nil
	now := metav1.Now()
	h.cr.SetDeletionTimestamp(&now)
	require.NoError(t, h.reconcile())
	assert.Contains(t, h.calls, "Delete")
	assert.Empty(t, h.ids)
}

// The status belongs to one CR: another one with the same name does not get
// it, and it is dropped once the CR is gone.
func TestReconcile_StatusOfCreatedIsNotSavedToAnotherCR(t *testing.T) {
	unavailable := apierrors.NewServiceUnavailable("etcdserver: request timed out")
	t.Run("created again", func(t *testing.T) {
		h := newUnsavedStatusHarness(t)
		h.patchErr = unavailable
		require.Error(t, h.reconcile())

		h.patchErr = nil
		h.newCR("uid-2")
		require.NoError(t, h.reconcile())
		assert.Equal(t, "id-2", h.storedID())
	})
	t.Run("gone", func(t *testing.T) {
		h := newUnsavedStatusHarness(t)
		h.patchErr = unavailable
		require.Error(t, h.reconcile())

		h.cr = nil
		require.NoError(t, h.reconcile())
		_, unsaved := h.r.unsavedStatus.Load(types.NamespacedName{Namespace: "default", Name: "mybook"})
		assert.False(t, unsaved)
	})
}

// The status is patched with what Create returned before ReadOne, which may
// retry for a while: a controller stopped from then on leaves the resource's
// identifiers on the CR, and the next reconcile finds the resource instead of
// creating it again.
func TestReconcilerCreate_PatchesStatusRightAfterCreate(t *testing.T) {
	calls, err := createRecorder(t, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"Create", "status patch", "ReadOne"}, calls)
}

func TestReconcilerCreate_StatusPatchAfterCreateRetriesTransientErrors(t *testing.T) {
	calls, err := createRecorder(t,
		apierrors.NewServiceUnavailable("etcdserver: request timed out"),
		apierrors.NewTooManyRequests("slow down", 1),
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"Create", "status patch", "status patch", "status patch", "ReadOne"}, calls)
}

// The retries stop once statusAfterCreateTimeout has passed, whatever the
// backoff has left, also in the middle of a wait between attempts. A timeout
// does not tell whether the patch was applied, so the CR is read again.
func TestReconcilerCreate_StatusPatchAfterCreateStopsAtTheDeadline(t *testing.T) {
	defer func(d time.Duration) { statusAfterCreateTimeout = d }(statusAfterCreateTimeout)
	defer func(b wait.Backoff) { statusAfterCreateBackoff = b }(statusAfterCreateBackoff)
	statusAfterCreateTimeout = 50 * time.Millisecond
	statusAfterCreateBackoff = wait.Backoff{Steps: 5, Duration: 5 * time.Second}

	start := time.Now()
	calls, err := createRecorder(t,
		apierrors.NewServerTimeout(schema.GroupResource{Resource: "books"}, "patch", 1),
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"Create", "status patch", "read", "ReadOne"}, calls)
	assert.Less(t, time.Since(start), time.Second)
}

// Any other error is not retried, and does not fail the create: the status
// patch at the end of the reconcile tries again. A 4xx shows that the patch
// was not applied, so the CR is not read again.
func TestReconcilerCreate_StatusPatchAfterCreateOtherErrors(t *testing.T) {
	calls, err := createRecorder(t,
		apierrors.NewForbidden(schema.GroupResource{Resource: "books"}, "mybook", errors.New("denied")),
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"Create", "status patch", "ReadOne"}, calls)
}

// An attempt that may have been applied counts even when the last one was
// rejected.
func TestReconcilerCreate_StatusPatchAfterCreateRejectedAfterTimeout(t *testing.T) {
	calls, err := createRecorder(t,
		apierrors.NewTimeoutError("request did not complete within requested timeout", 0),
		apierrors.NewForbidden(schema.GroupResource{Resource: "books"}, "mybook", errors.New("denied")),
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"Create", "status patch", "status patch", "read", "ReadOne"}, calls)
}

// statusPatchAfterCreate runs createResource for a managed resource whose
// Create succeeds, with ctx as the reconcile's context, and returns the number
// of attempts of the status patch right after Create. onCreate runs during
// Create, and patch returns the result of each attempt from the context that
// the attempt gets.
func statusPatchAfterCreate(
	t *testing.T,
	ctx context.Context,
	onCreate func(),
	patch func(context.Context) error,
) int {
	t.Helper()
	desired, desiredRTObj, _ := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	desiredRTObj.On("GetNamespace").Return("default")
	desiredRTObj.On("GetName").Return("mybook")
	created, _, _ := resourceMocks()
	observed, _, _ := resourceMocks()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("Create", ctx, desired).Return(created, nil).Run(func(mock.Arguments) { onCreate() })
	rm.On("ReadOne", ctx, created).Return(observed, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	rmf, rd := managedResourceManagerFactoryMocks(desired, created)
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())

	r, kc, _ := reconcilerMocks(rmf)
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", mock.Anything, desiredRTObj, mock.Anything).Return(
		func(ctx context.Context, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			return patch(ctx)
		},
	)
	rr, ok := r.(*resourceReconciler)
	require.True(t, ok)

	_, err := rr.createResource(ctx, rm, desired, desired)
	require.NoError(t, err)
	return len(statusWriter.Calls)
}

// The status patch right after Create is not canceled with the reconcile's
// context, and still retries once it is: a shutdown is when the patch matters
// most.
func TestReconcilerCreate_StatusPatchAfterCreateOutlivesTheReconcile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var patchErrs []error
	attempts := statusPatchAfterCreate(t, ctx, cancel, func(ctx context.Context) error {
		patchErrs = append(patchErrs, ctx.Err())
		if len(patchErrs) == 1 {
			return apierrors.NewServiceUnavailable("etcdserver: leader changed")
		}
		return nil
	})
	assert.Equal(t, 2, attempts)
	assert.Equal(t, []error{nil, nil}, patchErrs)
}

// statusAfterCreateTimeout also cuts the attempt in flight, down to the
// request to the API server.
func TestReconcilerCreate_StatusPatchAfterCreateCutsTheAttemptInFlight(t *testing.T) {
	defer func(d time.Duration) { statusAfterCreateTimeout = d }(statusAfterCreateTimeout)
	statusAfterCreateTimeout = 50 * time.Millisecond

	var patchErr error
	start := time.Now()
	// The patch reports success once cut, so that the CR is not read again.
	attempts := statusPatchAfterCreate(t, context.TODO(), func() {}, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			patchErr = ctx.Err()
		case <-time.After(5 * time.Second):
		}
		return nil
	})
	assert.Equal(t, 1, attempts)
	assert.ErrorIs(t, patchErr, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}

// TestReconcilerCreate_UnmanageOnAWSErrorWithoutPostCreateMarker asserts a plain
// AWS API error from Create still unmanages the resource, which is what lets the
// adoption logic run on subsequent reconciliations.
// See https://github.com/aws-controllers-k8s/runtime/pull/185.
func TestReconcilerCreate_UnmanageOnAWSErrorWithoutPostCreateMarker(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	desired, desiredRTObj, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	// A requeue carrying no AWS error is not wrapped, so it must not be mistaken
	// for a post-create failure.
	createErr := requeue.NeededAfter(
		fmt.Errorf("resource already exists"), time.Second,
	)
	require.False(ackerr.IsPostCreateError(createErr))

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, ackerr.NotFound,
	).Once()
	rm.On("Create", ctx, desired).Return(latest, awsError{})
	rm.On("IsSynced", ctx, latest).Return(false, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(false).Twice()
	rd.On("IsManaged", desired).Return(true)
	rd.On("MarkUnmanaged", desired)
	rd.On("MarkManaged", desired)
	rd.On("ResourceFromRuntimeObject", desiredRTObj).Return(desired)
	rd.On("Delta", desired, desired).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	rd.AssertCalled(t, "MarkUnmanaged", desired)
}

func TestReconcilerReadOnlyResource(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("my-read-only-book-arn")

	desired, _, metaObj := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationReadOnly: "true",
	})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On("MetaObject").Return(metav1.ObjectMeta{
		Annotations: map[string]string{
			ackv1alpha1.AnnotationReadOnly: "true",
		},
	})
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	).Once()
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertNumberOfCalls(t, "ReadOne", 1)
	rd.AssertCalled(t, "Delta", desired, latest)
	// Assert that the resource is not created or updated
	rm.AssertNotCalled(t, "Create", 0)
	rm.AssertNotCalled(t, "Update", 0)
}

func TestReconcilerAdoptResource(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	adoptionFieldsString := "{\"arn\": \"my-adopt-book-arn\"}"
	adoptionFields := map[string]string{
		"arn": "my-adopt-book-arn",
	}

	desired, _, metaObj := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On("MetaObject").Return(metav1.ObjectMeta{
		Annotations: map[string]string{
			ackv1alpha1.AnnotationAdoptionPolicy: "adopt",
			ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
		},
	})
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()
	desired.On("PopulateResourceFromAnnotation", adoptionFields).Return(nil)
	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	).Once()
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("IsManaged", desired).Return(false)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	rd.On("MarkAdopted", latest).Return()
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertNumberOfCalls(t, "ReadOne", 1)
	// Assert that the resource is not created or updated
	rm.AssertNotCalled(t, "Create", 0)
	rm.AssertNotCalled(t, "Update", 0)
	rm.AssertNotCalled(t, "Delta", 0)
}

func TestReconcilerAdoptedResourceNotFound_RecoverableCondition(t *testing.T) {
	assertNotFoundSetsRecoverableCondition(t, map[string]string{
		ackv1alpha1.AnnotationAdopted: "true",
	}, true, ackerr.AdoptedResourceNotFound)
}

func TestReconcilerAdoptPolicyResourceNotFound_RecoverableCondition(t *testing.T) {
	assertNotFoundSetsRecoverableCondition(t, map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt",
		ackv1alpha1.AnnotationAdoptionFields: "{\"arn\": \"my-adopt-book-arn\"}",
	}, false, ackerr.AdoptedResourceNotFound)
}

func TestReconcilerReadOnlyResourceNotFound_RecoverableCondition(t *testing.T) {
	assertNotFoundSetsRecoverableCondition(t, map[string]string{
		ackv1alpha1.AnnotationReadOnly: "true",
	}, true, ackerr.ReadOnlyResourceNotFound)
}

// assertNotFoundSetsRecoverableCondition runs Sync on a CR with the given
// annotations while ReadOne reports its AWS resource as not found. Sync must
// return wantErr and a copy of the CR whose conditions are Recoverable True
// with wantErr as the message, ResourceSynced Unknown and Ready False. It must
// leave the CR passed in without conditions and create nothing. Then
// HandleReconcileError must patch the copy's status.
func assertNotFoundSetsRecoverableCondition(
	t *testing.T,
	annotations map[string]string,
	isManaged bool,
	wantErr error,
) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()

	// copied is returned for every deep copy of desired. It keeps the
	// conditions written to it, so the condition getters read the final set.
	copied, copiedRTObj, _ := resourceMocks()
	var copiedConditions []*ackv1alpha1.Condition
	copied.On("Conditions").Return(func() []*ackv1alpha1.Condition {
		return copiedConditions
	})
	copied.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		copiedConditions = args.Get(0).([]*ackv1alpha1.Condition)
	})
	copied.On("PopulateResourceFromAnnotation", mock.Anything).Return(nil)

	desired, _, metaObj := resourceMocks()
	metaObj.SetAnnotations(annotations)
	for _, call := range desired.ExpectedCalls {
		if call.Method == "DeepCopy" {
			call.Unset()
			break
		}
	}
	desired.On("DeepCopy").Return(copied)
	var desiredConditions []*ackv1alpha1.Condition
	desired.On("Conditions").Return(func() []*ackv1alpha1.Condition {
		return desiredConditions
	})
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		desiredConditions = args.Get(0).([]*ackv1alpha1.Condition)
	})

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(desired, false, nil)
	rm.On("ReadOne", ctx, mock.Anything).Return(nil, ackerr.NotFound).Once()
	rm.On("IsSynced", ctx, mock.Anything).Return(false, nil)
	rmf, _ := managerFactoryMocks(desired, desired, isManaged)

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, mock.Anything, scmd).Return(nil)
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", withoutCancelContextMatcher, copiedRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	latest, err := r.Sync(ctx, rm, desired)
	assert.Equal(wantErr, err)
	require.Same(copied, latest)
	assert.Empty(desiredConditions)
	rm.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)

	recoverable := ackcondition.Recoverable(copied)
	require.NotNil(recoverable)
	assert.Equal(corev1.ConditionTrue, recoverable.Status)
	assert.Equal(wantErr.Error(), *recoverable.Message)
	synced := ackcondition.Synced(copied)
	require.NotNil(synced)
	assert.Equal(corev1.ConditionUnknown, synced.Status)
	ready := ackcondition.Ready(copied)
	require.NotNil(ready)
	assert.Equal(corev1.ConditionFalse, ready.Status)
	assert.Equal(string(ackv1alpha1.ConditionTypeRecoverable), *ready.Reason)

	_, err = r.HandleReconcileError(ctx, desired, latest, err)
	assert.Equal(wantErr, err)
	statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, copiedRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
}

func TestReconcilerAdopt_InvalidAdoptionPolicy_TerminalCondition(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()

	desired, _, metaObj := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "invalid-policy",
	})

	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		hasTerminal := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeTerminal {
				continue
			}
			hasTerminal = true
			assert.Equal(corev1.ConditionTrue, condition.Status)
			assert.Contains(*condition.Message, "unrecognized adoption policy invalid-policy")
		}
		assert.True(hasTerminal)
	}).Once()
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rmf, rd := managerFactoryMocks(desired, nil, false)
	rd.On("IsManaged", desired).Return(false)

	r, _, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	latest, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	assert.Equal(ackerr.Terminal, err)
	require.NotNil(latest)
	rm.AssertNotCalled(t, "ResolveReferences")
	rm.AssertNotCalled(t, "ReadOne")
	rm.AssertNotCalled(t, "Create")
	rm.AssertNotCalled(t, "Update")
}

func TestReconcilerAdopt_InvalidAdoptionFields_TerminalCondition(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()

	desired, _, metaObj := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt",
		ackv1alpha1.AnnotationAdoptionFields: "not-valid-json",
	})

	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		hasTerminal := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeTerminal {
				continue
			}
			hasTerminal = true
			assert.Equal(corev1.ConditionTrue, condition.Status)
			assert.Contains(*condition.Message, "failed to parse services.k8s.aws/adoption-fields annotation as JSON")
		}
		assert.True(hasTerminal)
	}).Once()
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rmf, rd := managerFactoryMocks(desired, nil, false)
	rd.On("IsManaged", desired).Return(false)

	r, _, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	latest, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	assert.Equal(ackerr.Terminal, err)
	require.NotNil(latest)
	rm.AssertNotCalled(t, "ReadOne")
	rm.AssertNotCalled(t, "Create")
	rm.AssertNotCalled(t, "Update")
}

func TestReconcilerAdoptOrCreateResource_Create(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	adoptionFieldsString := "{\"arn\": \"my-adopt-book-arn\"}"
	adoptionFields := map[string]string{
		"arn": "my-adopt-book-arn",
	}

	desired, desiredRTObj, metaObj := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})
	desired.On("PopulateResourceFromAnnotation", adoptionFields).Return(nil)

	ids := &ackmocks.AWSResourceIdentifiers{}

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On("MetaObject").Return(metav1.ObjectMeta{
		Annotations: map[string]string{
			ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
			ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
		},
	})
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		nil, ackerr.NotFound,
	).Once()
	rm.On("ReadOne", ctx, latest).Return(
		latest, nil,
	)
	rm.On("Create", ctx, desired).Return(
		latest, nil,
	).Once()
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("IsManaged", desired).Return(false).Once()
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	statusWriter.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	// The status patch right after Create. The mocks' DeepCopy returns the same
	// object, so the patched object is desired's.
	statusWriter.On("Patch", statusAfterCreateContextMatcher, desiredRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertNumberOfCalls(t, "ReadOne", 2)
	rm.AssertNumberOfCalls(t, "Create", 1)
	// Assert that the resource is not created or updated
	rm.AssertNotCalled(t, "Update", 0)
	rm.AssertNotCalled(t, "Delta", 0)
}

func TestReconcilerAdoptOrCreateResource_Adopt(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()
	adoptionFieldsString := "{\"arn\": \"my-adopt-book-arn\"}"
	adoptionFields := map[string]string{
		"arn": "my-adopt-book-arn",
	}

	desired, _, metaObj := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})

	ids := &ackmocks.AWSResourceIdentifiers{}
	delta := ackcompare.NewDelta()
	delta.Add("Spec", "val1", "val2")

	latest, latestRTObj, latestMetaObj := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		hasSynced := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeResourceSynced {
				continue
			}

			hasSynced = true
			assert.Equal(corev1.ConditionUnknown, condition.Status)
			assert.Equal(ackcondition.UnknownSyncedMessage, *condition.Message)
		}
		assert.True(hasSynced)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	latestMetaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	desired.On("PopulateResourceFromAnnotation", adoptionFields).Return(nil)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	).Once()
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)

	rd.On("IsManaged", desired).Return(false).Once()
	rd.On("IsManaged", desired).Return(true)
	rd.On("MarkAdopted", latest).Return().Once()
	latestMetaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
		ackv1alpha1.AnnotationAdopted:        "true",
	})

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	statusWriter.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil).Once()
	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	rm.AssertNumberOfCalls(t, "ReadOne", 1)
	// Assert that the resource is not created or updated
	rm.AssertNumberOfCalls(t, "Create", 0)
}

// adoptPathMocks wires an adopt-or-create reconcile where ReadOne finds the
// AWS resource and the CR is not yet managed, so Sync reaches
// setResourceManagedAndAdopted and runs both the status patch and the
// metadata+spec patch.
func adoptPathMocks(ctx context.Context) (
	acktypes.AWSResourceReconciler,
	*ackmocks.AWSResourceManager,
	*ackmocks.AWSResourceDescriptor,
	*ackmocks.AWSResource, // desired
	*ackmocks.AWSResource, // latest (ReadOne result)
	*ctrlrtclientmock.Client,
	*ctrlrtclientmock.SubResourceWriter,
) {
	adoptionFieldsString := "{\"arn\": \"my-adopt-book-arn\"}"
	adoptionFields := map[string]string{
		"arn": "my-adopt-book-arn",
	}

	desired, _, metaObj := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("PopulateResourceFromAnnotation", adoptionFields).Return(nil)
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})

	ids := &ackmocks.AWSResourceIdentifiers{}
	latest, latestRTObj, latestMetaObj := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()
	// patchWithRetry logs the object key on patch failure.
	latestRTObj.On("GetNamespace").Return("default")
	latestRTObj.On("GetName").Return("mybook")
	latestMetaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(desired, false, nil)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(latest, nil).Once()
	rm.On("IsSynced", ctx, latest).Return(true, nil)

	rmf, rd := managerFactoryMocks(desired, latest, false)
	rd.On("IsManaged", desired).Return(false)
	rd.On("ResourceFromRuntimeObject", latestRTObj).Return(latest)
	specDelta := ackcompare.NewDelta()
	specDelta.Add("Spec", "val1", "val2")
	rd.On("Delta", latest, latest).Return(specDelta)

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)

	return r, rm, rd, desired, latest, kc, statusWriter
}

// The observed Status must be persisted before the adopted annotation is
// written. If the order were reversed, a failure between the two writes would
// leave adopted=true with an empty Status, NeedAdoption would be false on the
// next reconcile, and the Status would never be recovered.
func TestReconcilerAdoptOrCreateResource_Adopt_PersistsStatusBeforeAdoptedAnnotation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()
	r, rm, rd, desired, latest, kc, statusWriter := adoptPathMocks(ctx)

	var order []string
	statusWriter.On(
		"Patch", withoutCancelContextMatcher, mock.Anything, mock.AnythingOfType("*client.mergeFromPatch"),
	).Return(nil).Run(func(mock.Arguments) { order = append(order, "status") })
	rd.On("MarkManaged", latest).Return().Run(func(mock.Arguments) { order = append(order, "managed") })
	rd.On("MarkAdopted", latest).Return().Run(func(mock.Arguments) { order = append(order, "adopted") })
	kc.On(
		"Patch", withoutCancelContextMatcher, mock.Anything, mock.AnythingOfType("*client.mergeFromPatch"),
	).Return(nil).Run(func(mock.Arguments) { order = append(order, "metadata") })

	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err) // requeue.Needed from the adopt-or-create branch

	require.GreaterOrEqual(len(order), 4, "expected status, managed, adopted and metadata writes, got %v", order)
	assert.Equal("status", order[0], "status must be persisted first, got %v", order)
	assert.Contains(order[1:], "managed")
	assert.Contains(order[1:], "adopted")
	assert.Contains(order[1:], "metadata")
}

// If persisting the observed Status fails, the resource must stay unmanaged
// and unadopted so that the next reconcile re-enters the adoption path.
func TestReconcilerAdoptOrCreateResource_Adopt_StatusPatchFailureLeavesUnadopted(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	r, rm, rd, desired, latest, kc, statusWriter := adoptPathMocks(ctx)

	statusErr := errors.New("status patch failed")
	statusWriter.On(
		"Patch", withoutCancelContextMatcher, mock.Anything, mock.AnythingOfType("*client.mergeFromPatch"),
	).Return(statusErr)
	rd.On("MarkManaged", latest).Return().Maybe()
	rd.On("MarkAdopted", latest).Return().Maybe()
	kc.On(
		"Patch", withoutCancelContextMatcher, mock.Anything, mock.AnythingOfType("*client.mergeFromPatch"),
	).Return(nil).Maybe()

	_, err := r.Sync(ctx, rm, desired)
	require.ErrorIs(err, statusErr)

	rd.AssertNotCalled(t, "MarkManaged", mock.Anything)
	rd.AssertNotCalled(t, "MarkAdopted", mock.Anything)
	kc.AssertNotCalled(t, "Patch", mock.Anything, mock.Anything, mock.Anything)
	rm.AssertNumberOfCalls(t, "Create", 0)
}

func TestReconcilerCreate_UnManagedResource_CheckReferencesResolveOnce(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	desired, desiredRTObj, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Times(2)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, ackerr.NotFound,
	).Once()
	rm.On("ReadOne", ctx, latest).Return(
		latest, nil,
	)
	rm.On("Create", ctx, desired).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	// Mark the resource as NotManaged before the Create call
	rd.On("IsManaged", desired).Return(false).Once()
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	statusWriter := acceptStatusPatches(kc)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// pointers returned from "client.MergeFrom" fails the equality check during
	// assertion even when parameters inside two objects are same.
	// hence we use mock.AnythingOfType parameter to assert patch call
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// NotFound error return from `AWSResourceManager.ReadOne()` that we end
	// up calling the AWSResourceManager.Create() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	// Make sure references are only resolved once for the resource creation.
	// Only before the ReadOne call do they need to be resolved, and then the
	// referenced values are cleared when calling patch so they aren't persisted to etcd.
	rm.AssertNumberOfCalls(t, "ResolveReferences", 1)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rm.AssertCalled(t, "Create", ctx, desired)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// The status is patched once, right after Create; the patch at the end of
	// the reconcile is HandleReconcileError's, which Sync does not call. (The
	// mocks' DeepCopy returns the same object, so the patched object is
	// desired's.)
	statusWriter.AssertNumberOfCalls(t, "Patch", 1)
	statusWriter.AssertCalled(t, "Patch", statusAfterCreateContextMatcher, desiredRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "IsSynced", ctx, latest)
	rm.AssertNumberOfCalls(t, "EnsureTags", 2)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerCreate_ManagedResource_CheckReferencesResolveOnce(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	desired, desiredRTObj, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Once()
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, ackerr.NotFound,
	).Once()
	rm.On("ReadOne", ctx, latest).Return(
		latest, nil,
	)
	rm.On("Create", ctx, desired).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	statusWriter := acceptStatusPatches(kc)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// pointers returned from "client.MergeFrom" fails the equality check during
	// assertion even when parameters inside two objects are same.
	// hence we use mock.AnythingOfType parameter to assert patch call
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// NotFound error return from `AWSResourceManager.ReadOne()` that we end
	// up calling the AWSResourceManager.Create() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	// Make sure references are resolved once for the resource creation when
	// the resource is already managed
	rm.AssertNumberOfCalls(t, "ResolveReferences", 1)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rm.AssertCalled(t, "Create", ctx, desired)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// The status is patched once, right after Create; the patch at the end of
	// the reconcile is HandleReconcileError's, which Sync does not call. (The
	// mocks' DeepCopy returns the same object, so the patched object is
	// desired's.)
	statusWriter.AssertNumberOfCalls(t, "Patch", 1)
	statusWriter.AssertCalled(t, "Patch", statusAfterCreateContextMatcher, desiredRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "IsSynced", ctx, latest)
	rm.AssertNumberOfCalls(t, "EnsureTags", 1)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	).Once()
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("FilterSystemTags", mock.Anything, []string{})
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(
		delta,
	).Once()
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// pointers returned from "client.MergeFrom" fails the equality check during
	// assertion even when parameters inside two objects are same.
	// hence we use mock.AnythingOfType parameter to assert patch call
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// non-error return from `AWSResourceManager.ReadOne()` and the
	// `AWSResourceDescriptor.Delta()` returned a non-empty Delta, that we end
	// up calling the AWSResourceManager.Update() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	// Assert that References are resolved only once during resource update
	rm.AssertNumberOfCalls(t, "ResolveReferences", 1)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	rm.AssertCalled(t, "Update", ctx, desired, latest, delta)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "IsSynced", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_ResourceNotSynced(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		// Synced condition is false because rm.IsSynced() method returns
		// False
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, ackcondition.NotSyncedMessage, *cond.Message)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(false, nil)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(
		delta,
	).Once()
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// pointers returned from "client.MergeFrom" fails the equality check during
	// assertion even when parameters inside two objects are same.
	// hence we use mock.AnythingOfType parameter to assert patch call
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// non-error return from `AWSResourceManager.ReadOne()` and the
	// `AWSResourceDescriptor.Delta()` returned a non-empty Delta, that we end
	// up calling the AWSResourceManager.Update() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	rm.AssertCalled(t, "Update", ctx, desired, latest, delta)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "IsSynced", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_NoDelta_ResourceNotSynced(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		// Synced condition is false because rm.IsSynced() method returns
		// False
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, ackcondition.NotSyncedMessage, *cond.Message)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(false, nil)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(delta)

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("Delta", latest, latest).Return(delta)

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// pointers returned from "client.MergeFrom" fails the equality check during
	// assertion even when parameters inside two objects are same.
	// hence we use mock.AnythingOfType parameter to assert patch call
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// non-error return from `AWSResourceManager.ReadOne()` and the
	// `AWSResourceDescriptor.Delta()` returned a non-empty Delta, that we end
	// up calling the AWSResourceManager.Update() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	// Update is not called because there is no delta
	rm.AssertNotCalled(t, "Update", ctx, desired, latest, delta)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "IsSynced", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_NoDelta_ResourceSynced(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		// Synced condition is true because rm.IsSynced() method returns
		// True
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
		assert.Equal(t, ackcondition.SyncedMessage, *cond.Message)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(true, nil)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(delta)

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("Delta", latest, latest).Return(delta)

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// pointers returned from "client.MergeFrom" fails the equality check during
	// assertion even when parameters inside two objects are same.
	// hence we use mock.AnythingOfType parameter to assert patch call
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// non-error return from `AWSResourceManager.ReadOne()` and the
	// `AWSResourceDescriptor.Delta()` returned a non-empty Delta, that we end
	// up calling the AWSResourceManager.Update() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	// Update is not called because there is no delta
	rm.AssertNotCalled(t, "Update", ctx, desired, latest, delta)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "IsSynced", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_IsSyncedError(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	syncedError := errors.New("rm.IsSynced failed")

	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		// Synced condition is false because rm.IsSynced() method returns
		// an error
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, ackcondition.NotSyncedMessage, *cond.Message)
		assert.Equal(t, syncedError.Error(), *cond.Reason)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(
		true, syncedError)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(
		delta,
	).Once()
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// pointers returned from "client.MergeFrom" fails the equality check during
	// assertion even when parameters inside two objects are same.
	// hence we use mock.AnythingOfType parameter to assert patch call
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// non-error return from `AWSResourceManager.ReadOne()` and the
	// `AWSResourceDescriptor.Delta()` returned a non-empty Delta, that we end
	// up calling the AWSResourceManager.Update() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	rm.AssertCalled(t, "Update", ctx, desired, latest, delta)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "IsSynced", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_PatchMetadataAndSpec_DiffInMetadata(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, latestMetaObj := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	// Note the change in annotations
	latestMetaObj.SetAnnotations(map[string]string{"a": "b"})

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(
		delta,
	).Once()
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)
	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	rm.AssertCalled(t, "Update", ctx, desired, latest, delta)
	kc.AssertCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	latest.AssertCalled(t, "DeepCopy")
	latest.AssertCalled(t, "SetStatus", latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_PatchMetadataAndSpec_DiffInSpec(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		hasSynced := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeResourceSynced {
				continue
			}

			hasSynced = true
			assert.Equal(corev1.ConditionTrue, condition.Status)
			assert.Equal(ackcondition.SyncedMessage, *condition.Message)
		}
		assert.True(hasSynced)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()
	// Note no change to metadata...

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(
		delta,
	)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)
	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	_, err := r.Sync(ctx, rm, desired)
	require.Nil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	rm.AssertCalled(t, "Update", ctx, desired, latest, delta)
	kc.AssertCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerHandleReconcilerError_PatchStatus_Latest(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, latestMetaObj := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	latestMetaObj.SetAnnotations(map[string]string{"a": "b"})

	rmf, _ := managedResourceManagerFactoryMocks(desired, latest)
	r, kc, _ := reconcilerMocks(rmf)

	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	_, err := r.HandleReconcileError(ctx, desired, latest, nil)
	require.Nil(err)
	statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// The HandleReconcilerError function never updates spec or metadata, so
	// even though there is a change to the annotations we expect no call to
	// patch the spec/metadata...
	kc.AssertNotCalled(t, "Patch")
}

func TestReconcilerHandleReconcilerError_NoPatchStatus_NoLatest(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()

	rmf, _ := managedResourceManagerFactoryMocks(desired, nil)
	r, kc, _ := reconcilerMocks(rmf)

	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)

	_, err := r.HandleReconcileError(ctx, desired, nil, nil)
	require.Nil(err)
	// If latest is nil, we should not call patch status...
	statusWriter.AssertNotCalled(t, "Patch")
	// The HandleReconcilerError function never updates spec or metadata, so
	// even though there is a change to the annotations we expect no call to
	// patch the spec/metadata...
	kc.AssertNotCalled(t, "Patch")
}

func TestReconcilerUpdate_ErrorInLateInitialization(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	requeueError := requeue.NeededAfter(errors.New("error from late initialization"), time.Duration(0)*time.Second)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		hasSynced := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeResourceSynced {
				continue
			}
			hasSynced = true
			// Even though mocked IsSynced method returns (true, nil),
			// the reconciler error from late initialization correctly causes
			// the ResourceSynced condition to be Unknown since the reconciler
			// error is not a Terminal error.
			assert.Equal(corev1.ConditionUnknown, condition.Status)
			assert.Equal(ackcondition.UnknownSyncedMessage, *condition.Message)
			assert.Equal(requeueError.Error(), *condition.Reason)
		}
		assert.True(hasSynced)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", desired).Return(true)
	rd.On("Delta", desired, latest).Return(
		delta,
	).Once()
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	rm.On("LateInitialize", ctx, latest).Return(latest, requeueError)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	_, err := r.Sync(ctx, rm, desired)
	// Assert the error from late initialization
	require.NotNil(err)
	assert.Equal(requeueError, err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertCalled(t, "Delta", desired, latest)
	rm.AssertCalled(t, "Update", ctx, desired, latest, delta)
	// No difference in desired, latest metadata and spec
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	rm.AssertCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_ResourceNotManaged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, _, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	terminalCondition := ackv1alpha1.Condition{
		Type:    ackv1alpha1.ConditionTypeTerminal,
		Status:  corev1.ConditionTrue,
		Reason:  &ackcondition.NotManagedReason,
		Message: &ackcondition.NotManagedMessage,
	}
	// Return empty conditions for first two times
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{}).Times(2)
	// Once the terminal condition is added, return terminal condition
	// These calls will be made from ensureConditions method, which sets
	// ACK.ResourceSynced condition correctly
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{&terminalCondition})

	// Verify once when the terminal condition is set
	latest.On("ReplaceConditions", mock.AnythingOfType("[]*v1alpha1.Condition")).Return([]*ackv1alpha1.Condition{&terminalCondition}).Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		hasTerminal := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeTerminal {
				continue
			}

			hasTerminal = true
			assert.Equal(terminalCondition.Message, condition.Message)
			assert.Equal(terminalCondition.Reason, condition.Reason)
		}
		assert.True(hasTerminal)
	}).Once()

	// Verify again when ResourceSynced condition is set that both Terminal
	// and ResourceSynced condition are present
	latest.On("ReplaceConditions", mock.AnythingOfType("[]*v1alpha1.Condition")).Return([]*ackv1alpha1.Condition{&terminalCondition}).Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		hasTerminal := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeTerminal {
				continue
			}

			hasTerminal = true
			assert.Equal(terminalCondition.Message, condition.Message)
			assert.Equal(terminalCondition.Reason, condition.Reason)
		}
		assert.True(hasTerminal)

		hasSynced := false
		for _, condition := range conditions {
			if condition.Type != ackv1alpha1.ConditionTypeResourceSynced {
				continue
			}
			hasSynced = true
			// The terminal error from reconciler correctly causes
			// the ResourceSynced condition to be False
			assert.Equal(corev1.ConditionFalse, condition.Status)
			assert.Equal(ackcondition.NotSyncedMessage, *condition.Message)
		}
		assert.True(hasSynced)
	}).Once()
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return()

	rm := &ackmocks.AWSResourceManager{}
	rmf, rd := managerFactoryMocks(desired, latest, false)

	r, _, scmd := reconcilerMocks(rmf)
	rd.On("IsManaged", desired).Return(false)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, false, nil,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("IsSynced", ctx, latest).Return(true, nil)

	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	assert.Equal(ackerr.Terminal, err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertCalled(t, "ReadOne", ctx, desired)
	rd.AssertNotCalled(t, "Delta", desired, latest)
	rm.AssertNotCalled(t, "Update", ctx, desired, latest, delta)
	rm.AssertNotCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_ResolveReferencesError(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	resolveReferenceError := errors.New("failed to resolve reference")

	// resourceReconciler.ensureConditions will ensure that if the resource
	// manager has not set any Conditions on the resource, that at least an
	// ACK.ResourceSynced condition with status Unknown will be set on the
	// resource.
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeReferencesResolved, cond.Type)
		// The non-terminal reconciler error causes the ReferencesResolved
		// condition to be Unknown
		assert.Equal(t, corev1.ConditionUnknown, cond.Status)
		assert.Equal(t, ackcondition.FailedReferenceResolutionMessage, *cond.Message)
		assert.Equal(t, resolveReferenceError.Error(), *cond.Reason)
	})

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, true, resolveReferenceError,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("Delta", desired, latest).Return(
		delta,
	).Once()
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// non-error return from `AWSResourceManager.ReadOne()` and the
	// `AWSResourceDescriptor.Delta()` returned a non-empty Delta, that we end
	// up calling the AWSResourceManager.Update() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertNotCalled(t, "ReadOne", ctx, desired)
	rd.AssertNotCalled(t, "Delta", desired, latest)
	rm.AssertNotCalled(t, "Update", ctx, desired, latest, delta)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertNotCalled(t, "LateInitialize", ctx, latest)
	rm.AssertNotCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcilerUpdate_EnsureControllerTagsError(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	arn := ackv1alpha1.AWSResourceName("mybook-arn")

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("ARN").Return(&arn)

	latest, latestRTObj, _ := resourceMocks()
	latest.On("Identifiers").Return(ids)

	ensureControllerTagsError := errors.New("failed to ensure controller tags")

	// resourceReconciler.ensureConditions will ensure that if the resource
	// manager has not set any Conditions on the resource, that at least an
	// ACK.ResourceSynced condition with status Unknown will be set on the
	// resource.
	latest.On("Conditions").Return([]*ackv1alpha1.Condition{})
	latest.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		assert.Equal(t, 1, len(conditions))
		cond := conditions[0]
		assert.Equal(t, ackv1alpha1.ConditionTypeResourceSynced, cond.Type)
		// The non-terminal reconciler error causes the ResourceSynced
		// condition to be False
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, ackcondition.NotSyncedMessage, *cond.Message)
		assert.Equal(t, ensureControllerTagsError.Error(), *cond.Reason)
	})

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(desired, false, nil)
	rm.On("ClearResolvedReferences", desired).Return(desired)
	rm.On("ClearResolvedReferences", latest).Return(latest)
	rm.On("ReadOne", ctx, desired).Return(
		latest, nil,
	)
	rm.On("Update", ctx, desired, latest, delta).Return(
		latest, nil,
	)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("Delta", desired, latest).Return(
		delta,
	).Once()
	rd.On("Delta", desired, latest).Return(ackcompare.NewDelta())

	rm.On("LateInitialize", ctx, latest).Return(latest, nil)
	rm.On("IsSynced", ctx, latest).Return(true, nil)
	rd.On("Delta", latest, latest).Return(ackcompare.NewDelta())

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(
		ensureControllerTagsError,
	)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	// With the above mocks and below assertions, we check that if we got a
	// non-error return from `AWSResourceManager.ReadOne()` and the
	// `AWSResourceDescriptor.Delta()` returned a non-empty Delta, that we end
	// up calling the AWSResourceManager.Update() call in the Reconciler.Sync()
	// method,
	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	rm.AssertCalled(t, "ResolveReferences", ctx, nil, desired)
	rm.AssertNotCalled(t, "ReadOne", ctx, desired)
	rd.AssertNotCalled(t, "Delta", desired, latest)
	rm.AssertNotCalled(t, "Update", ctx, desired, latest, delta)
	// No changes to metadata or spec so Patch on the object shouldn't be done
	kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	// Only the HandleReconcilerError wrapper function ever calls patchResourceStatus
	kc.AssertNotCalled(t, "Status")
	rm.AssertNotCalled(t, "LateInitialize", ctx, latest)
	rm.AssertCalled(t, "EnsureTags", ctx, desired, scmd)
}

func TestReconcile_AccountDrifted(t *testing.T) {
	require := require.New(t)

	ctx := context.TODO()
	req := ctrlrt.Request{
		NamespacedName: types.NamespacedName{
			Namespace: "production",
			Name:      "mybook",
		},
	}

	// Create resource with existing account
	existingAccount := ackv1alpha1.AWSAccountID("111111111111")

	desired, _, metaObj := resourceMocks()
	metaObj.SetNamespace("production")

	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("Region").Return(nil)
	ids.On("OwnerAccountID").Return(&existingAccount)
	desired.On("Identifiers").Return(ids)
	// The resource was in sync before the account changed.
	conditions := []*ackv1alpha1.Condition{
		{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionTrue},
		{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue},
	}
	desired.On("Conditions").Return(func() []*ackv1alpha1.Condition { return conditions })
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Run(func(args mock.Arguments) {
		conditions = args.Get(0).([]*ackv1alpha1.Condition)
	}).Return()
	desired.On("IsBeingDeleted").Return(false)

	// Setup resource descriptor
	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(schema.GroupVersionKind{
		Group:   "test.services.k8s.aws",
		Kind:    "Book",
		Version: "v1alpha1",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)

	// Setup service controller
	sc := &ackmocks.ServiceController{}
	sc.On("GetMetadata").Return(acktypes.ServiceControllerMetadata{})
	sc.On("NewAWSConfig",
		mock.Anything,
		mock.AnythingOfType("v1alpha1.AWSRegion"),
		mock.Anything,
		mock.AnythingOfType("v1alpha1.AWSResourceName"),
		mock.AnythingOfType("schema.GroupVersionKind"),
		mock.Anything, // labels map[string]string
	).Return(aws.Config{}, nil)

	// Get fakeLogger
	zapOptions := ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}
	fakeLogger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions))

	// Create fake k8s client with namespace that has owner account annotation
	k8sClient := k8sfake.NewSimpleClientset()

	// Create namespace with owner account annotation
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "production",
			Annotations: map[string]string{
				ackv1alpha1.AnnotationOwnerAccountID: "222222222222",
			},
		},
	}
	k8sClient.CoreV1().Namespaces().Create(context.Background(), namespace, metav1.CreateOptions{})

	// Create CARM configmap
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ackrtcache.ACKRoleAccountMap,
			Namespace: "ack-system",
		},
		Data: map[string]string{
			"222222222222": "arn:aws:iam::222222222222:role/ACKRole",
		},
	}
	k8sClient.CoreV1().ConfigMaps("ack-system").Create(context.Background(), configMap, metav1.CreateOptions{})

	// Create caches with the k8s client
	caches := ackrtcache.New(fakeLogger, ackrtcache.Config{}, featuregate.FeatureGates{})
	irscaches := iamroleselector.NewCache(fakeLogger)

	// Run the caches
	stopCh := make(chan struct{})
	defer close(stopCh)
	caches.Run(k8sClient)

	// Wait for caches to sync
	time.Sleep(100 * time.Millisecond)

	kc := &ctrlrtclientmock.Client{}
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	rm := &ackmocks.AWSResourceManager{}
	rmf := &ackmocks.AWSResourceManagerFactory{}
	rmf.On("ResourceDescriptor").Return(rd)
	rmf.On("ManagerFor",
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.AnythingOfType("v1alpha1.AWSAccountID"),
		mock.AnythingOfType("v1alpha1.AWSRegion"),
		mock.AnythingOfType("v1alpha1.AWSResourceName"),
	).Return(rm, nil)
	rm.On("ResolveReferences", mock.Anything, mock.Anything, mock.Anything).Return(
		desired, false, nil,
	)
	rm.On("EnsureTags", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rm.On("FilterSystemTags", mock.Anything, []string{})

	// Create reconciler with namespace cache
	r := &resourceReconciler{
		reconciler: reconciler{
			kc:        kc,
			sc:        sc,
			log:       fakeLogger,
			cfg:       ackcfg.Config{AccountID: "333333333333"},
			carmCache: caches,
			irsCache:  irscaches,
			metrics:   ackmetrics.NewMetrics("test"),
		},
		rmf: rmf,
		rd:  rd,
	}

	apiReader := &ctrlrtclientmock.Reader{}
	// Reconcile reads the resource with its own context, see withShutdownGrace.
	apiReader.On("Get", mock.Anything, req.NamespacedName, mock.AnythingOfType("*runtime.fakeBook")).Return(nil)
	r.apiReader = apiReader

	// Call Reconcile
	_, err := r.Reconcile(ctx, req)

	// Should get an error for the account drift
	require.NotNil(err)
	assert.Contains(t, err.Error(), "Resource already exists in account 111111111111")
	assert.Contains(t, err.Error(), "but the role used for reconciliation is in account 222222222222")

	// The CR shows it, instead of keeping the conditions it had.
	assertDriftConditions(t, desired, err)
	statusWriter.AssertCalled(t, "Patch", mock.Anything, mock.Anything, mock.Anything)
}

// assertDriftConditions checks that res reports err, a drift, as an error the
// controller recovers from: ACK.Recoverable is True with the error,
// ACK.ResourceSynced is Unknown, Ready is False with the error, and there is
// no ACK.Terminal. It also checks that err is not terminal, so the resource
// is requeued.
func assertDriftConditions(t *testing.T, res acktypes.AWSResource, err error) {
	t.Helper()
	assert.NotErrorIs(t, err, ackerr.Terminal)
	var terminalErr *ackerr.TerminalError
	assert.False(t, errors.As(err, &terminalErr), "a drift must not be a terminal error")

	assert.Nil(t, ackcondition.Terminal(res))
	recoverable := ackcondition.Recoverable(res)
	require.NotNil(t, recoverable)
	assert.Equal(t, corev1.ConditionTrue, recoverable.Status)
	assert.Equal(t, err.Error(), *recoverable.Message)
	synced := ackcondition.Synced(res)
	require.NotNil(t, synced)
	assert.Equal(t, corev1.ConditionUnknown, synced.Status)
	ready := ackcondition.Ready(res)
	require.NotNil(t, ready)
	assert.Equal(t, corev1.ConditionFalse, ready.Status)
	assert.Equal(t, err.Error(), *ready.Message)
	assert.Equal(t, string(ackv1alpha1.ConditionTypeRecoverable), *ready.Reason)
}

// The resource's target region no longer matches the region it exists in. The
// reconciliation stops, and the CR shows the drift.
func TestReconcile_RegionDrifted(t *testing.T) {
	t.Run("region annotation", func(t *testing.T) {
		desired, err := reconcileRegionDrift(t, map[string]string{
			ackv1alpha1.AnnotationRegion: "eu-central-1",
		})
		require.Error(t, err)
		assert.Equal(t, "Resource already exists in region us-west-2, but the desired state specifies region eu-central-1. ", err.Error())
		assertDriftConditions(t, desired, err)
	})
	t.Run("controller region", func(t *testing.T) {
		desired, err := reconcileRegionDrift(t, map[string]string{})
		require.Error(t, err)
		assert.Equal(t, "Resource already exists in region us-west-2, but the desired state specifies region eu-west-1. ", err.Error())
		assertDriftConditions(t, desired, err)
	})
}

// reconcileRegionDrift reconciles a resource that exists in us-west-2 and has
// the supplied annotations, with a controller running in eu-west-1. It
// returns the resource, with the conditions the reconciliation left on it,
// and the reconciliation error.
func reconcileRegionDrift(
	t *testing.T,
	annotations map[string]string,
) (*ackmocks.AWSResource, error) {
	ctx := context.TODO()
	req := ctrlrt.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "mybook"},
	}

	existingRegion := ackv1alpha1.AWSRegion("us-west-2")
	desired, _, metaObj := resourceMocks()
	metaObj.SetAnnotations(annotations)
	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("Region").Return(&existingRegion)
	ids.On("OwnerAccountID").Return(nil)
	desired.On("Identifiers").Return(ids)
	conditions := []*ackv1alpha1.Condition{
		{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionTrue},
		{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue},
	}
	desired.On("Conditions").Return(func() []*ackv1alpha1.Condition { return conditions })
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Run(func(args mock.Arguments) {
		conditions = args.Get(0).([]*ackv1alpha1.Condition)
	}).Return()

	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(schema.GroupVersionKind{
		Group:   "test.services.k8s.aws",
		Kind:    "Book",
		Version: "v1alpha1",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)

	zapOptions := ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}
	fakeLogger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions))
	kc := &ctrlrtclientmock.Client{}
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	apiReader := &ctrlrtclientmock.Reader{}
	apiReader.On("Get", mock.Anything, req.NamespacedName, mock.AnythingOfType("*runtime.fakeBook")).Return(nil)

	r := &resourceReconciler{
		reconciler: reconciler{
			kc:        kc,
			apiReader: apiReader,
			log:       fakeLogger,
			cfg:       ackcfg.Config{Region: "eu-west-1"},
			carmCache: ackrtcache.New(fakeLogger, ackrtcache.Config{}, featuregate.FeatureGates{}),
			irsCache:  iamroleselector.NewCache(fakeLogger),
			metrics:   ackmetrics.NewMetrics("test"),
		},
		rd: rd,
	}

	_, err := r.Reconcile(ctx, req)
	statusWriter.AssertCalled(t, "Patch", mock.Anything, mock.Anything, mock.Anything)
	return desired, err
}

func TestReconcile_NamespaceEndpointURL(t *testing.T) {
	t.Run("http rejected", func(t *testing.T) {
		desired, sc, err := reconcileNamespaceEndpointURL(t, ackcfg.Config{}, "http://example.invalid")
		require.Error(t, err)
		assert.Equal(t, `services.k8s.aws/endpoint-url annotation on namespace "default": `+
			"using an unsafe endpoint is not allowed, set --allow-unsafe-aws-endpoint-urls to allow it", err.Error())
		assertDriftConditions(t, desired, err)
		sc.AssertNotCalled(t, "NewAWSConfig", mock.Anything, mock.Anything, mock.Anything,
			mock.Anything, mock.Anything, mock.Anything)
	})
	t.Run("no scheme rejected", func(t *testing.T) {
		desired, sc, err := reconcileNamespaceEndpointURL(t, ackcfg.Config{AllowUnsafeEndpointURL: true}, "example.invalid:80")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be an absolute https URL")
		assertDriftConditions(t, desired, err)
		sc.AssertNotCalled(t, "NewAWSConfig", mock.Anything, mock.Anything, mock.Anything,
			mock.Anything, mock.Anything, mock.Anything)
	})
	for name, tc := range map[string]struct {
		cfg      ackcfg.Config
		endpoint string
	}{
		"https allowed":               {ackcfg.Config{}, "https://example.invalid"},
		"http allowed when permitted": {ackcfg.Config{AllowUnsafeEndpointURL: true}, "http://localhost:4566"},
	} {
		t.Run(name, func(t *testing.T) {
			_, sc, err := reconcileNamespaceEndpointURL(t, tc.cfg, tc.endpoint)
			require.EqualError(t, err, "stop")
			sc.AssertCalled(t, "NewAWSConfig", mock.Anything, mock.Anything, &tc.endpoint,
				mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

// reconcileNamespaceEndpointURL reconciles a resource in a namespace whose
// endpoint-url annotation is endpoint. NewAWSConfig returns an error, so the
// reconciliation stops there if it gets that far.
func reconcileNamespaceEndpointURL(
	t *testing.T,
	cfg ackcfg.Config,
	endpoint string,
) (*ackmocks.AWSResource, *ackmocks.ServiceController, error) {
	ctx := context.TODO()
	req := ctrlrt.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "mybook"},
	}

	desired, _, _ := resourceMocks()
	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("Region").Return(nil)
	ids.On("OwnerAccountID").Return(nil)
	desired.On("Identifiers").Return(ids)
	var conditions []*ackv1alpha1.Condition
	desired.On("Conditions").Return(func() []*ackv1alpha1.Condition { return conditions })
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Run(func(args mock.Arguments) {
		conditions = args.Get(0).([]*ackv1alpha1.Condition)
	}).Return()

	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(schema.GroupVersionKind{
		Group:   "test.services.k8s.aws",
		Kind:    "Book",
		Version: "v1alpha1",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)

	sc := &ackmocks.ServiceController{}
	sc.On("NewAWSConfig", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything,
	).Return(aws.Config{}, errors.New("stop"))

	fakeLogger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}))
	kc := &ctrlrtclientmock.Client{}
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	apiReader := &ctrlrtclientmock.Reader{}
	apiReader.On("Get", mock.Anything, req.NamespacedName, mock.AnythingOfType("*runtime.fakeBook")).Return(nil)

	carmCache := ackrtcache.New(fakeLogger, ackrtcache.Config{}, featuregate.FeatureGates{})
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	carmCache.Namespaces.Run(k8sfake.NewSimpleClientset(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "default",
			Annotations: map[string]string{ackv1alpha1.AnnotationEndpointURL: endpoint},
		},
	}), stopCh)
	require.Eventually(t, carmCache.Namespaces.HasSynced, 5*time.Second, 10*time.Millisecond)

	cfg.Region = "us-west-2"
	r := &resourceReconciler{
		reconciler: reconciler{
			sc:        sc,
			kc:        kc,
			apiReader: apiReader,
			log:       fakeLogger,
			cfg:       cfg,
			carmCache: carmCache,
			irsCache:  iamroleselector.NewCache(fakeLogger),
			metrics:   ackmetrics.NewMetrics("test"),
		},
		rd: rd,
	}

	_, err := r.Reconcile(ctx, req)
	return desired, sc, err
}

// conditionsInStatus is an AWSResource that keeps its conditions in the
// status.conditions of its object, as the generated resources do, so that a
// status patch built from it carries them. Its DeepCopy is a real copy, which
// the mocks' is not.
type conditionsInStatus struct{ *uResource }

func (r conditionsInStatus) Conditions() []*ackv1alpha1.Condition {
	raw, _, _ := k8sobj.NestedSlice(r.obj.Object, "status", "conditions")
	b, _ := json.Marshal(raw)
	var conditions []*ackv1alpha1.Condition
	_ = json.Unmarshal(b, &conditions)
	return conditions
}

func (r conditionsInStatus) ReplaceConditions(conditions []*ackv1alpha1.Condition) {
	b, _ := json.Marshal(conditions)
	var raw []interface{}
	_ = json.Unmarshal(b, &raw)
	_ = k8sobj.SetNestedSlice(r.obj.Object, raw, "status", "conditions")
}

func (r conditionsInStatus) DeepCopy() acktypes.AWSResource {
	return conditionsInStatus{&uResource{obj: r.obj.DeepCopy()}}
}

// The status patch for a drift replaces the conditions the resource had with
// the three that report the drift, and changes nothing else.
func TestFailBeforeSync_PatchesOnlyTheConditions(t *testing.T) {
	desired := conditionsInStatus{newUResource(nil, map[string]interface{}{"name": "mybook"})}
	desired.obj.SetNamespace("default")
	desired.obj.SetName("mybook")
	desired.obj.SetGeneration(3)
	require.NoError(t, k8sobj.SetNestedField(desired.obj.Object, "arn:aws:iam::111111111111:policy/mybook", "status", "ackResourceMetadata", "arn"))
	desired.ReplaceConditions([]*ackv1alpha1.Condition{
		{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionTrue},
		{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue},
		{Type: ackv1alpha1.ConditionTypeReferencesResolved, Status: corev1.ConditionTrue},
		{Type: ackv1alpha1.ConditionTypeLateInitialized, Status: corev1.ConditionTrue},
	})

	var sent map[string]interface{}
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		data, err := args.Get(2).(client.Patch).Data(args.Get(1).(client.Object))
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &sent))
	}).Return(nil)
	kc := &ctrlrtclientmock.Client{}
	kc.On("Status").Return(statusWriter)
	zapOptions := ctrlrtzap.Options{Development: true, Level: zapcore.InfoLevel}
	r := &resourceReconciler{
		reconciler: reconciler{
			kc:  kc,
			log: ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions)),
		},
	}

	result, err := r.failBeforeSync(context.TODO(), desired, nil, errors.New("drifted"))
	require.EqualError(t, err, "drifted")
	assert.Equal(t, ctrlrt.Result{}, result)

	require.Len(t, sent, 1, "the patch changes only the status: %v", sent)
	status, ok := sent["status"].(map[string]interface{})
	require.True(t, ok)
	require.Len(t, status, 1, "the patch changes only the conditions: %v", status)
	got := map[string]string{}
	for _, c := range status["conditions"].([]interface{}) {
		c := c.(map[string]interface{})
		got[c["type"].(string)] = fmt.Sprintf("%v %v %v %v", c["status"], c["reason"], c["message"], c["observedGeneration"])
	}
	assert.Equal(t, map[string]string{
		"ACK.Recoverable":    "True <nil> drifted 3",
		"ACK.ResourceSynced": "Unknown drifted " + ackcondition.UnknownSyncedMessage + " 3",
		"Ready":              "False ACK.Recoverable drifted 3",
	}, got)
}

// preDeleteDescriptorMock implements both AWSResourceDescriptor and
// AWSResourceDescriptorWithPreDeleteDelta so the reconciler's type
// assertion succeeds in pre-delete sync tests.
type preDeleteDescriptorMock struct {
	ackmocks.AWSResourceDescriptor
}

// DeltaForPreDelete satisfies the AWSResourceDescriptorWithPreDeleteDelta
// interface. It delegates to the testify mock machinery.
func (d *preDeleteDescriptorMock) DeltaForPreDelete(a, b acktypes.AWSResource) (*ackcompare.Delta, acktypes.AWSResource) {
	ret := d.Called(a, b)
	return ret.Get(0).(*ackcompare.Delta), ret.Get(1).(acktypes.AWSResource)
}

// newPreDeleteReconciler builds a resourceReconciler wired to the given
// descriptor for pre-delete sync tests.
func newPreDeleteReconciler(
	rd acktypes.AWSResourceDescriptor,
) (*resourceReconciler, *ctrlrtclientmock.Client) {
	zapOpts := ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}
	logger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOpts))
	cfg := ackcfg.Config{
		DeletionPolicy: ackv1alpha1.DeletionPolicyDelete,
		FeatureGates: featuregate.FeatureGates{
			featuregate.ReadOnlyResources: {Enabled: true},
			featuregate.ResourceAdoption:  {Enabled: true},
		},
	}
	metrics := ackmetrics.NewMetrics("bookstore")

	sc := &ackmocks.ServiceController{}
	sc.On("GetMetadata").Return(acktypes.ServiceControllerMetadata{})

	kc := &ctrlrtclientmock.Client{}

	rmf := &ackmocks.AWSResourceManagerFactory{}
	rmf.On("ResourceDescriptor").Return(rd)
	rmf.On("RequeueOnSuccessSeconds").Return(0)

	rec := &resourceReconciler{
		reconciler: reconciler{
			sc:        sc,
			kc:        kc,
			log:       logger.WithName("ackrt"),
			cfg:       cfg,
			metrics:   metrics,
			carmCache: ackrtcache.Caches{},
			irsCache:  &iamroleselector.Cache{},
		},
		rmf: rmf,
		rd:  rd,
	}
	return rec, kc
}

// newMockRes creates a mock AWSResource with standard bookstore metadata
// and the deletion-policy annotation set to "delete".
func newMockRes() (*ackmocks.AWSResource, *k8sobj.Unstructured) {
	objKind := &k8srtschemamocks.ObjectKind{}
	objKind.On("GroupVersionKind").Return(
		k8srtschema.GroupVersionKind{
			Group:   "bookstore.services.k8s.aws",
			Kind:    "Book",
			Version: "v1alpha1",
		},
	)
	rtObj := &ctrlrtclientmock.Object{}
	rtObj.On("GetObjectKind").Return(objKind)
	rtObj.On("DeepCopyObject").Return(rtObj)

	metaObj := &k8sobj.Unstructured{}
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationDeletionPolicy: string(ackv1alpha1.DeletionPolicyDelete),
	})
	metaObj.SetNamespace("default")
	metaObj.SetName("mybook")
	metaObj.SetGeneration(int64(1))

	res := &ackmocks.AWSResource{}
	res.On("MetaObject").Return(metaObj)
	res.On("RuntimeObject").Return(rtObj)
	res.On("DeepCopy").Return(res)
	res.On("SetStatus", mock.Anything).Return()
	return res, metaObj
}

// TestPreDeleteSync_ReadOneNotFound verifies that when ReadOne returns
// NotFound during deletion, the finalizer is removed and neither Update
// nor Delete is called.
func TestPreDeleteSync_ReadOneNotFound(t *testing.T) {
	require := require.New(t)

	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "bookstore.services.k8s.aws", Kind: "Book",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})

	desired, _ := newMockRes()
	desired.On("IsBeingDeleted").Return(true)
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()

	rd.On("IsManaged", desired).Return(true)
	rd.On("MarkUnmanaged", desired).Return()
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)
	// Delta is called by patchResourceMetadataAndSpec inside setResourceUnmanaged
	noDelta := ackcompare.NewDelta()
	rd.On("Delta", mock.Anything, mock.Anything).Return(noDelta)

	rec, kc := newPreDeleteReconciler(rd)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ReadOne", mock.Anything, desired).Return(nil, ackerr.NotFound)
	rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(desired)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	// Patch for setResourceUnmanaged
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	ctx := context.Background()
	_, err := rec.reconcile(ctx, rm, desired)
	require.NoError(err)

	// Update and Delete should never be called
	rm.AssertNotCalled(t, "Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	rm.AssertNotCalled(t, "Delete", mock.Anything, mock.Anything)
}

// TestPreDeleteSync_ReadOneError verifies that when ReadOne returns a
// non-NotFound error, the error is returned and neither Update nor Delete
// is called.
func TestPreDeleteSync_ReadOneError(t *testing.T) {
	assert := assert.New(t)

	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "bookstore.services.k8s.aws", Kind: "Book",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})

	desired, _ := newMockRes()
	desired.On("IsBeingDeleted").Return(true)
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()

	rd.On("IsManaged", desired).Return(true)

	rec, _ := newPreDeleteReconciler(rd)

	readOneErr := errors.New("DescribeCluster API throttled")
	rm := &ackmocks.AWSResourceManager{}
	rm.On("ReadOne", mock.Anything, desired).Return(nil, readOneErr)
	rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)

	ctx := context.Background()
	_, err := rec.reconcile(ctx, rm, desired)
	assert.Error(err)
	assert.Equal(readOneErr, err)

	rm.AssertNotCalled(t, "Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	rm.AssertNotCalled(t, "Delete", mock.Anything, mock.Anything)
}

// TestPreDeleteSync_DescriptorImplementsDeltaForPreDelete verifies that when
// the resource descriptor implements AWSResourceDescriptorWithPreDeleteDelta,
// the DeltaForPreDelete method is used (not the standard Delta).
func TestPreDeleteSync_DescriptorImplementsDeltaForPreDelete(t *testing.T) {
	require := require.New(t)

	rd := &preDeleteDescriptorMock{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "bookstore.services.k8s.aws", Kind: "Book",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})

	desired, _ := newMockRes()
	desired.On("IsBeingDeleted").Return(true)
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()

	observed, _ := newMockRes()

	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("MarkUnmanaged", mock.Anything).Return()
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)
	// Delta is called by patchResourceMetadataAndSpec (in setResourceUnmanaged
	// and in the post-delete patch path). We set up a no-diff delta.
	noDelta := ackcompare.NewDelta()
	rd.On("Delta", mock.Anything, mock.Anything).Return(noDelta)

	// DeltaForPreDelete returns a delta with a spec difference and a merged resource
	preDeleteDelta := ackcompare.NewDelta()
	preDeleteDelta.Add("Spec.DeletionProtectionEnabled", true, false)
	merged, _ := newMockRes()
	rd.On("DeltaForPreDelete", desired, observed).Return(preDeleteDelta, merged)

	rec, kc := newPreDeleteReconciler(rd)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ReadOne", mock.Anything, desired).Return(observed, nil)
	rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(desired)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	// Update succeeds — receives the merged resource (observed + pre-delete fields from desired)
	updated, _ := newMockRes()
	rm.On("Update", mock.Anything, merged, observed, preDeleteDelta).Return(updated, nil)

	// Delete succeeds — receives the updated resource
	rm.On("Delete", mock.Anything, updated).Return(updated, nil)

	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	ctx := context.Background()
	_, err := rec.reconcile(ctx, rm, desired)
	require.NoError(err)

	// DeltaForPreDelete should have been called
	rd.AssertCalled(t, "DeltaForPreDelete", desired, observed)
	rm.AssertCalled(t, "Update", mock.Anything, merged, observed, preDeleteDelta)
	rm.AssertCalled(t, "Delete", mock.Anything, updated)
}

// TestPreDeleteSync_DescriptorDoesNotImplementDeltaForPreDelete verifies that
// when the resource descriptor does NOT implement
// AWSResourceDescriptorWithPreDeleteDelta, preDeleteSync returns observed
// directly (no-op) and deletion proceeds.
func TestPreDeleteSync_DescriptorDoesNotImplementDeltaForPreDelete(t *testing.T) {
	require := require.New(t)

	// Use the plain AWSResourceDescriptor mock — no DeltaForPreDelete method.
	rd := &ackmocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "bookstore.services.k8s.aws", Kind: "Book",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})

	desired, _ := newMockRes()
	desired.On("IsBeingDeleted").Return(true)
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()

	observed, _ := newMockRes()

	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("MarkUnmanaged", mock.Anything).Return()
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)
	// Delta is called by patchResourceMetadataAndSpec — no-diff
	noDelta := ackcompare.NewDelta()
	rd.On("Delta", mock.Anything, mock.Anything).Return(noDelta)

	rec, kc := newPreDeleteReconciler(rd)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ReadOne", mock.Anything, desired).Return(observed, nil)
	rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(desired)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	// Delete succeeds — preDeleteSync is a no-op, so Delete receives observed
	rm.On("Delete", mock.Anything, observed).Return(observed, nil)

	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	ctx := context.Background()
	_, err := rec.reconcile(ctx, rm, desired)
	require.NoError(err)

	// Update should NOT be called — preDeleteSync short-circuits
	rm.AssertNotCalled(t, "Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	rm.AssertCalled(t, "Delete", mock.Anything, observed)
}

// TestPreDeleteSync_DeletionProtectionScenario is an end-to-end scenario:
// desired has DeletionProtectionEnabled=false, observed has true.
// Verifies Update is called (to disable protection) then Delete is called
// with the synced resource.
func TestPreDeleteSync_DeletionProtectionScenario(t *testing.T) {
	require := require.New(t)

	rd := &preDeleteDescriptorMock{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "dsql.services.k8s.aws", Kind: "Cluster",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})

	desired, _ := newMockRes()
	desired.On("IsBeingDeleted").Return(true)
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()

	observed, _ := newMockRes()

	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("MarkUnmanaged", mock.Anything).Return()
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)
	noDelta := ackcompare.NewDelta()
	rd.On("Delta", mock.Anything, mock.Anything).Return(noDelta)

	// DeltaForPreDelete detects the DeletionProtectionEnabled difference
	preDeleteDelta := ackcompare.NewDelta()
	preDeleteDelta.Add("Spec.DeletionProtectionEnabled", true, false)
	merged, _ := newMockRes()
	rd.On("DeltaForPreDelete", desired, observed).Return(preDeleteDelta, merged)

	rec, kc := newPreDeleteReconciler(rd)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ReadOne", mock.Anything, desired).Return(observed, nil)
	rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(desired)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	// Update succeeds — protection is now disabled on AWS side
	synced, _ := newMockRes()
	rm.On("Update", mock.Anything, merged, observed, preDeleteDelta).Return(synced, nil)

	// Delete succeeds with the synced resource
	rm.On("Delete", mock.Anything, synced).Return(synced, nil)

	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	ctx := context.Background()
	_, err := rec.reconcile(ctx, rm, desired)
	require.NoError(err)

	// Verify the call order: Update before Delete
	rm.AssertCalled(t, "Update", mock.Anything, merged, observed, preDeleteDelta)
	rm.AssertCalled(t, "Delete", mock.Anything, synced)
}

// TestPreDeleteSync_UpdateAndDeleteBothFail verifies that when the
// pre-delete sync update fails, deletion is NOT attempted and the update
// error is returned directly for requeue.
func TestPreDeleteSync_UpdateAndDeleteBothFail(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	rd := &preDeleteDescriptorMock{}
	rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
		Group: "dsql.services.k8s.aws", Kind: "Cluster",
	})
	rd.On("EmptyRuntimeObject").Return(&fakeBook{})

	desired, _ := newMockRes()
	desired.On("IsBeingDeleted").Return(true)
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()

	observed, _ := newMockRes()

	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)
	noDelta := ackcompare.NewDelta()
	rd.On("Delta", mock.Anything, mock.Anything).Return(noDelta)

	// DeltaForPreDelete detects a difference
	preDeleteDelta := ackcompare.NewDelta()
	preDeleteDelta.Add("Spec.DeletionProtectionEnabled", true, false)
	merged, _ := newMockRes()
	rd.On("DeltaForPreDelete", desired, observed).Return(preDeleteDelta, merged)

	rec, kc := newPreDeleteReconciler(rd)

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ReadOne", mock.Anything, desired).Return(observed, nil)
	rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(desired)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	// Update fails
	updateErr := fmt.Errorf("AccessDeniedException: not authorized")
	rm.On("Update", mock.Anything, merged, observed, preDeleteDelta).Return(nil, updateErr)

	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	ctx := context.Background()
	_, err := rec.reconcile(ctx, rm, desired)
	require.Error(err)

	// Error should be the update error
	assert.Contains(err.Error(), "AccessDeniedException")

	// Delete should NOT have been called — fail fast on pre-delete sync error
	rm.AssertNotCalled(t, "Delete", mock.Anything, mock.Anything)
}

func TestReconcilerSync_CrossNamespaceReferenceRejected(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx := context.TODO()

	desired, _, _ := resourceMocks()
	desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()

	crossNsErr := ackerr.ResourceReferenceCrossNamespaceNotAllowedFor(
		"default", "other-ns", "my-ref",
	)

	// When ResolveReferences returns a cross-namespace error, the reconciler
	// should set ReferencesResolved=False on the resource and return the
	// error without calling ReadOne.
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Return().Run(func(args mock.Arguments) {
		conditions := args.Get(0).([]*ackv1alpha1.Condition)
		// Find the ReferencesResolved condition
		var refCond *ackv1alpha1.Condition
		for _, c := range conditions {
			if c.Type == ackv1alpha1.ConditionTypeReferencesResolved {
				refCond = c
				break
			}
		}
		require.NotNil(refCond, "expected ReferencesResolved condition to be set")
		assert.Equal(corev1.ConditionFalse, refCond.Status,
			"ReferencesResolved should be False for cross-namespace rejection")
		assert.Equal(ackcondition.FailedReferenceResolutionMessage, *refCond.Message)
		assert.Contains(*refCond.Reason, "cross-namespace resource reference is not allowed")
		assert.Contains(*refCond.Reason, "default")
		assert.Contains(*refCond.Reason, "other-ns")
		assert.Contains(*refCond.Reason, "my-ref")
	})

	rm := &ackmocks.AWSResourceManager{}
	rm.On("ResolveReferences", ctx, nil, desired).Return(
		desired, true, crossNsErr,
	)
	rm.On("ClearResolvedReferences", desired).Return(desired)

	latest, latestRTObj, _ := resourceMocks()
	rm.On("ClearResolvedReferences", latest).Return(latest)
	// ReadOne should NOT be called — set it up but assert it's never invoked
	rm.On("ReadOne", ctx, desired).Return(latest, nil)

	rmf, _ := managedResourceManagerFactoryMocks(desired, latest)

	r, kc, scmd := reconcilerMocks(rmf)
	rm.On("EnsureTags", ctx, desired, scmd).Return(nil)
	kc.On("Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)

	_, err := r.Sync(ctx, rm, desired)
	require.NotNil(err)
	assert.True(errors.Is(err, ackerr.ResourceReferenceCrossNamespaceNotAllowed),
		"error should wrap ResourceReferenceCrossNamespaceNotAllowed sentinel")

	// ReadOne must NOT be invoked when references fail to resolve
	rm.AssertNotCalled(t, "ReadOne", ctx, desired)
	// No downstream operations should occur
	rm.AssertNotCalled(t, "Create", ctx, desired)
	rm.AssertNotCalled(t, "Update")
	rm.AssertNotCalled(t, "LateInitialize")
	rm.AssertNotCalled(t, "EnsureTags", ctx, desired, scmd)
}

// secretReconciler builds a minimal reconciler with the supplied
// cross-namespace flag and a mocked apiReader for exercising
// SecretValueFromReference.
func secretReconciler(
	enableCrossNamespace bool,
) (*reconciler, *ctrlrtclientmock.Reader) {
	zapOptions := ctrlrtzap.Options{Development: true, Level: zapcore.InfoLevel}
	logger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions))
	apiReader := &ctrlrtclientmock.Reader{}
	r := &reconciler{
		apiReader: apiReader,
		log:       logger,
		cfg: ackcfg.Config{
			EnableCrossNamespace: enableCrossNamespace,
		},
	}
	return r, apiReader
}

// expectSecretGet wires the mocked apiReader to return an Opaque secret with
// the supplied key/value for a Get against the given namespace/name.
func expectSecretGet(
	apiReader *ctrlrtclientmock.Reader,
	namespace, name, key, value string,
) {
	apiReader.On(
		"Get", mock.Anything,
		types.NamespacedName{Namespace: namespace, Name: name},
		mock.AnythingOfType("*v1.Secret"),
	).Run(func(args mock.Arguments) {
		secret := args.Get(2).(*corev1.Secret)
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{key: []byte(value)}
	}).Return(nil)
}

func ctxWithNamespace(ns string) context.Context {
	return context.WithValue(context.Background(), "resourceNamespace", ns)
}

func newSecretRef(namespace, name, key string) *ackv1alpha1.SecretKeyReference {
	ref := &ackv1alpha1.SecretKeyReference{Key: key}
	ref.Namespace = namespace
	ref.Name = name
	return ref
}

func TestSecretValueFromReference_SameNamespace(t *testing.T) {
	r, apiReader := secretReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "pw", "value")

	// Empty namespace falls back to the owner namespace; allowed regardless
	// of the flag.
	val, err := r.SecretValueFromReference(ctx, newSecretRef("", "sec", "pw"))

	require.NoError(t, err)
	assert.Equal(t, "value", val)
}

func TestSecretValueFromReference_ExplicitSameNamespace(t *testing.T) {
	r, apiReader := secretReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "pw", "value")

	val, err := r.SecretValueFromReference(ctx, newSecretRef("ns-a", "sec", "pw"))

	require.NoError(t, err)
	assert.Equal(t, "value", val)
}

func TestSecretValueFromReference_CrossNamespace_FlagDisabled(t *testing.T) {
	r, _ := secretReconciler(false)
	ctx := ctxWithNamespace("ns-a")

	val, err := r.SecretValueFromReference(ctx, newSecretRef("ns-b", "sec", "pw"))

	require.Error(t, err)
	assert.Empty(t, val)
	// The error must be terminal so the caller's condition machinery sets
	// ACK.Terminal, and must wrap the cross-namespace sentinel.
	var termErr *ackerr.TerminalError
	assert.True(t, errors.As(err, &termErr),
		"expected a terminal error, got %T", err)
	assert.True(t,
		errors.Is(err, ackerr.ResourceReferenceCrossNamespaceNotAllowed),
		"error should wrap the cross-namespace sentinel: %v", err)
}

func TestSecretValueFromReference_CrossNamespace_FlagEnabled(t *testing.T) {
	r, apiReader := secretReconciler(true)
	ctx := ctxWithNamespace("ns-a")
	// With the flag enabled the secret is fetched from the target namespace.
	expectSecretGet(apiReader, "ns-b", "sec", "pw", "value")

	val, err := r.SecretValueFromReference(ctx, newSecretRef("ns-b", "sec", "pw"))

	require.NoError(t, err)
	assert.Equal(t, "value", val)
}

func TestSecretValueFromReference_NilRef(t *testing.T) {
	r, _ := secretReconciler(false)
	val, err := r.SecretValueFromReference(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, val)
}

// secretWriteReconciler adds a kube client mock accepting any Patch.
func secretWriteReconciler(
	enableCrossNamespace bool,
) (*reconciler, *ctrlrtclientmock.Reader, *ctrlrtclientmock.Client) {
	r, apiReader := secretReconciler(enableCrossNamespace)
	kc := &ctrlrtclientmock.Client{}
	kc.On("Patch", mock.Anything, mock.AnythingOfType("*v1.Secret"), mock.Anything).Return(nil)
	r.kc = kc
	return r, apiReader, kc
}

// assertSecretPatched asserts that exactly one Patch carried key=value. The
// target namespace is pinned by the NamespacedName given to expectSecretGet.
func assertSecretPatched(
	t *testing.T,
	kc *ctrlrtclientmock.Client,
	key, value string,
) {
	t.Helper()
	kc.AssertNumberOfCalls(t, "Patch", 1)
	secret := kc.Calls[0].Arguments.Get(1).(*corev1.Secret)
	assert.Equal(t, value, string(secret.Data[key]))
}

func TestWriteToSecret_EmptyNamespace(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "old", "x")

	// Empty namespace falls back to the owner namespace.
	err := r.WriteToSecret(ctx, "value", "", "sec", "tls.crt")

	require.NoError(t, err)
	assertSecretPatched(t, kc, "tls.crt", "value")
}

func TestWriteToSecret_ExplicitSameNamespace(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "old", "x")

	err := r.WriteToSecret(ctx, "value", "ns-a", "sec", "tls.crt")

	require.NoError(t, err)
	assertSecretPatched(t, kc, "tls.crt", "value")
}

func TestWriteToSecret_CrossNamespace_FlagDisabled(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(false)
	ctx := ctxWithNamespace("ns-a")

	err := r.WriteToSecret(ctx, "value", "ns-b", "sec", "tls.crt")

	require.Error(t, err)
	var termErr *ackerr.TerminalError
	assert.True(t, errors.As(err, &termErr),
		"expected a terminal error, got %T", err)
	assert.True(t,
		errors.Is(err, ackerr.ResourceReferenceCrossNamespaceNotAllowed),
		"error should wrap the cross-namespace sentinel: %v", err)
	// The target Secret is neither read nor written.
	apiReader.AssertNotCalled(t, "Get", mock.Anything, mock.Anything, mock.Anything)
	kc.AssertNotCalled(t, "Patch", mock.Anything, mock.Anything, mock.Anything)
}

func TestWriteToSecret_CrossNamespace_FlagEnabled(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(true)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-b", "sec", "old", "x")

	err := r.WriteToSecret(ctx, "value", "ns-b", "sec", "tls.crt")

	require.NoError(t, err)
	assertSecretPatched(t, kc, "tls.crt", "value")
}

// resourceMockReturningCopy builds an AWSResource mock whose DeepCopy returns
// the supplied distinct mock. resourceMocks stubs DeepCopy to return the
// receiver, which cannot express "was this resource copied?".
func resourceMockReturningCopy(cp acktypes.AWSResource) *ackmocks.AWSResource {
	objKind := &k8srtschemamocks.ObjectKind{}
	objKind.On("GroupVersionKind").Return(
		k8srtschema.GroupVersionKind{
			Group:   "bookstore.services.k8s.aws",
			Kind:    "Book",
			Version: "v1alpha1",
		},
	)
	rtObj := &ctrlrtclientmock.Object{}
	rtObj.On("GetObjectKind").Return(objKind)
	rtObj.On("DeepCopyObject").Return(rtObj)

	metaObj := &k8sobj.Unstructured{}
	metaObj.SetAnnotations(map[string]string{})
	metaObj.SetNamespace("default")
	metaObj.SetName("mybook")

	res := &ackmocks.AWSResource{}
	res.On("MetaObject").Return(metaObj)
	res.On("RuntimeObject").Return(rtObj)
	res.On("DeepCopy").Return(cp)
	return res
}

// TestReconcilerUpdate_PassesCopyOfDesiredToUpdate is a regression test for
// status writes being silently dropped.
//
// ACK permits a resource manager's Update to return the object it was given,
// and hand-written customUpdate implementations do (ecr-controller's
// customUpdateRepository, ec2-controller's customUpdateManagedPrefixList). If
// that object were the stored `desired`, it would also be the base of the
// status merge patch in patchResourceStatus -- base and target would be the
// same object, the computed patch would be `{}`, and any status the manager
// just set would never reach the API server.
//
// updateResource must therefore hand Update a copy, never `desired` itself.
func TestReconcilerUpdate_PassesCopyOfDesiredToUpdate(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desiredCopy, _, _ := resourceMocks()
	desired := resourceMockReturningCopy(desiredCopy)
	latest, _, _ := resourceMocks()

	// The copy adopts the observed status but keeps its own conditions. Stand in
	// for a condition the reconcile already set, e.g. ACK.ReferencesResolved.
	inFlight := []*ackv1alpha1.Condition{
		{Type: ackv1alpha1.ConditionTypeReferencesResolved, Status: corev1.ConditionTrue},
	}
	desiredCopy.On("Conditions").Return(inFlight)
	desiredCopy.On("ReplaceConditions", inFlight).Return()

	rm := &ackmocks.AWSResourceManager{}
	// Model a customUpdate that hands back the resource it was given.
	rm.On("Update", ctx, mock.Anything, latest, delta).Return(desiredCopy, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", latest).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	updated, err := rr.updateResource(ctx, rm, desired, latest)
	require.NoError(err)

	// Update received the copy, not the stored desired.
	rm.AssertCalled(t, "Update", ctx, desiredCopy, latest, delta)
	rm.AssertNotCalled(t, "Update", ctx, desired, latest, delta)
	// So a manager that returns its input cannot alias the patch base.
	require.NotSame(acktypes.AWSResource(desired), updated)
	// And the copy carries the observed status, not the last-persisted one.
	// resourceMocks' DeepCopy returns the receiver, so the argument is `latest`.
	desiredCopy.AssertCalled(t, "SetStatus", latest)
	// ...while keeping its own conditions rather than adopting latest's, so a
	// condition set by a ReadOne hook cannot suppress ensureConditions and
	// ACK.ReferencesResolved is not lost.
	desiredCopy.AssertCalled(t, "ReplaceConditions", inFlight)
}

// referenceEnsuringRM decorates a mocked resource manager with the optional
// acktypes.ReferenceEnsurer interface, which generated references.go implements
// for a resource carrying a nested cross-resource reference. The generated mocks
// are built from AWSResourceManager and so do not carry the method, which is what
// keeps controllers generated before it existed working unchanged.
type referenceEnsuringRM struct {
	*ackmocks.AWSResourceManager

	calls   []ensureCall
	returns acktypes.AWSResource
}

type ensureCall struct {
	from acktypes.AWSResource
	to   acktypes.AWSResource
}

func (rm *referenceEnsuringRM) EnsureReferences(
	from acktypes.AWSResource,
	to acktypes.AWSResource,
) acktypes.AWSResource {
	rm.calls = append(rm.calls, ensureCall{from: from, to: to})
	if rm.returns != nil {
		return rm.returns
	}
	return to
}

// TestReconcilerUpdate_EnsuresReferencesAfterUpdate verifies the restoration runs
// immediately after rm.Update returns, is handed the DECLARED resource as its
// source, and that the object it returns is what goes on to be patched.
//
// The source matters: `reconcileDesired` is what Update is given, and a manager
// may mutate what it is handed -- apigateway's ApiKey sdkUpdate assigns
// desired.ko.Spec.StageKeys straight from the response -- so only `desired` is a
// reliable record of what the user declared.
func TestReconcilerUpdate_EnsuresReferencesAfterUpdate(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	latest, _, _ := resourceMocks()
	// updateResource deep-copies desired and transplants the observed status onto
	// the copy; resourceMocks' DeepCopy returns the receiver, so wire these here.
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	// What rm.Update hands back: rebuilt from the response, nested refs dropped.
	updatedByAWS, _, _ := resourceMocks()
	// What the generated method returns: the above, with references restored.
	restored, _, _ := resourceMocks()

	inner := &ackmocks.AWSResourceManager{}
	inner.On("Update", ctx, mock.Anything, latest, delta).Return(updatedByAWS, nil)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	rm := &referenceEnsuringRM{AWSResourceManager: inner, returns: restored}

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	out, err := rr.updateResource(ctx, rm, desired, latest)
	require.NoError(err)

	require.Len(rm.calls, 1, "restoration must run once, right after Update")
	require.Same(acktypes.AWSResource(desired), rm.calls[0].from,
		"source must be the declared resource, not the copy handed to Update")
	require.Same(acktypes.AWSResource(updatedByAWS), rm.calls[0].to,
		"target must be the object Update returned")

	// The restored object is what gets cleaned and patched; otherwise the
	// restoration would be computed and thrown away.
	inner.AssertCalled(t, "ClearResolvedReferences", acktypes.AWSResource(restored))
	inner.AssertNotCalled(t, "ClearResolvedReferences", acktypes.AWSResource(updatedByAWS))
	require.Same(acktypes.AWSResource(restored), out)
}

// TestReconcilerUpdate_LateInitializeIsNotAffectedByEnsureReferences pins why the
// restoration lives on the Create and Update paths rather than in
// patchResourceMetadataAndSpec.
//
// lateInitializeResource patches with the AWS-observed object as its BASE, not the
// declared resource. Hooked into the shared patch path the restoration would have
// been handed a source carrying no references at all, so it must never run there.
func TestReconcilerUpdate_LateInitializeIsNotAffectedByEnsureReferences(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	desired, _, _ := resourceMocks()
	latest, _, _ := resourceMocks()
	lateInited, _, _ := resourceMocks()

	inner := &ackmocks.AWSResourceManager{}
	inner.On("LateInitialize", ctx, latest).Return(lateInited, nil)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	rm := &referenceEnsuringRM{AWSResourceManager: inner}

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", mock.Anything).Return(true)
	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	out, err := rr.lateInitializeResource(ctx, rm, desired, latest)
	require.NoError(err)

	require.Empty(rm.calls,
		"reference restoration must not run on the late-init patch")
	require.Same(acktypes.AWSResource(lateInited), out,
		"the late-initialized object must survive to be patched")
}

// TestReconcilerCreate_EnsuresReferencesAfterCreate verifies the same restoration
// on the create path, where the corruption is otherwise introduced on the very
// first reconcile.
func TestReconcilerCreate_EnsuresReferencesAfterCreate(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	desired, _, _ := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	createdByAWS, _, _ := resourceMocks()
	observed, _, _ := resourceMocks()
	restored, _, _ := resourceMocks()

	inner := &ackmocks.AWSResourceManager{}
	inner.On("Create", ctx, desired).Return(createdByAWS, nil)
	inner.On("ReadOne", ctx, mock.Anything).Return(observed, nil)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	rm := &referenceEnsuringRM{AWSResourceManager: inner, returns: restored}

	rmf, rd := managedResourceManagerFactoryMocks(desired, createdByAWS)
	// Already managed, so createResource goes straight to rm.Create.
	rd.On("IsManaged", mock.Anything).Return(true)
	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	acceptStatusPatches(kc)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	_, err := rr.createResource(ctx, rm, desired, desired)
	require.NoError(err)

	require.Len(rm.calls, 1, "restoration must run once, right after Create")
	// resourceMocks wires DeepCopy to return the receiver, so this cannot tell a
	// copy from the original; TestReconcilerCreate_PassesCopyToCreate pins that
	// separately.
	require.Same(acktypes.AWSResource(desired), rm.calls[0].from)
	require.Same(acktypes.AWSResource(createdByAWS), rm.calls[0].to)
}

// TestReconcilerUpdate_WithoutEnsurerIsUnaffected verifies the type assertion
// degrades cleanly: a manager that does not implement the optional interface --
// every controller generated before it existed -- takes the original path, with
// the object Update returned flowing through untouched.
func TestReconcilerUpdate_WithoutEnsurerIsUnaffected(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	latest, _, _ := resourceMocks()
	// updateResource deep-copies desired and transplants the observed status onto
	// the copy; resourceMocks' DeepCopy returns the receiver, so wire these here.
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	updatedByAWS, _, _ := resourceMocks()

	rm := &ackmocks.AWSResourceManager{}
	rm.On("Update", ctx, mock.Anything, latest, delta).Return(updatedByAWS, nil)
	rm.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	rm.On("FilterSystemTags", mock.Anything, mock.Anything)

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	out, err := rr.updateResource(ctx, rm, desired, latest)
	require.NoError(err)

	rm.AssertCalled(t, "ClearResolvedReferences", acktypes.AWSResource(updatedByAWS))
	require.Same(acktypes.AWSResource(updatedByAWS), out)
}

// TestReconcilerCreate_PassesCopyToCreate pins that createResource hands Create a
// copy and keeps `desired` as the reference source, mirroring updateResource.
//
// Generated sdkCreate only deep-copies the resource it is given partway through: a
// `custom_implementation` returns before that point and a
// sdk_create_pre_build_request hook runs before it, so either can mutate the object
// it receives. Two controllers use the first route and ten the second. None of
// those resources has a struct-nested reference today, so none gets a generated
// EnsureReferences, but the restoration must not depend on that continuing to hold.
func TestReconcilerCreate_PassesCopyToCreate(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	// A distinct copy, so "which object went where?" is answerable.
	desiredCopy, _, _ := resourceMocks()
	desired := resourceMockReturningCopy(desiredCopy)
	// The status patch right after Create copies the status onto a copy of
	// desired, then onto desired.
	for _, res := range []*ackmocks.AWSResource{desiredCopy, desired} {
		res.On("Conditions").Return([]*ackv1alpha1.Condition{})
		res.On("ReplaceConditions", mock.Anything).Return()
		res.On("SetStatus", mock.Anything).Return()
	}
	createdByAWS, _, _ := resourceMocks()
	observed, _, _ := resourceMocks()

	inner := &ackmocks.AWSResourceManager{}
	inner.On("Create", ctx, desiredCopy).Return(createdByAWS, nil)
	inner.On("ReadOne", ctx, mock.Anything).Return(observed, nil)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	rm := &referenceEnsuringRM{AWSResourceManager: inner}

	rmf, rd := managedResourceManagerFactoryMocks(desired, createdByAWS)
	rd.On("IsManaged", mock.Anything).Return(true)
	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	acceptStatusPatches(kc)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	_, err := rr.createResource(ctx, rm, desired, desired)
	require.NoError(err)

	// Create gets the copy, never the stored object.
	inner.AssertCalled(t, "Create", ctx, acktypes.AWSResource(desiredCopy))
	inner.AssertNotCalled(t, "Create", ctx, acktypes.AWSResource(desired))

	// The reference source is the untouched `desired`.
	require.Len(rm.calls, 1)
	require.Same(acktypes.AWSResource(desired), rm.calls[0].from,
		"references must be sourced from `desired`, which Create never saw")
}

// TestReconcilerCreate_EnsuresReferencesOnCreateError pins that the restoration runs
// even when Create returns an error.
//
// A resource manager may hand back a non-nil resource alongside a requeue error while
// an asynchronous create is in flight, and many do. That object reaches the caller
// either way, so it should carry the declared references on the error path too.
func TestReconcilerCreate_EnsuresReferencesOnCreateError(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	desired, _, _ := resourceMocks()
	partial, _, _ := resourceMocks()
	restored, _, _ := resourceMocks()

	createErr := requeue.NeededAfter(errors.New("still creating"), time.Second)

	inner := &ackmocks.AWSResourceManager{}
	inner.On("Create", ctx, mock.Anything).Return(partial, createErr)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	rm := &referenceEnsuringRM{AWSResourceManager: inner, returns: restored}

	rmf, rd := managedResourceManagerFactoryMocks(desired, partial)
	rd.On("IsManaged", mock.Anything).Return(true)
	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	out, err := rr.createResource(ctx, rm, desired, desired)
	require.Error(err)

	require.Len(rm.calls, 1,
		"restoration must run even though Create returned an error")
	require.Same(acktypes.AWSResource(desired), rm.calls[0].from)
	require.Same(acktypes.AWSResource(partial), rm.calls[0].to)
	require.Same(acktypes.AWSResource(restored), out,
		"the restored object must be what is handed back on the error path")

	// ReadOne is never reached, so the error short-circuit still holds.
	inner.AssertNotCalled(t, "ReadOne", mock.Anything, mock.Anything)
}

// TestReconcilerUpdate_EnsuresReferencesOnUpdateError is the update-path counterpart
// of TestReconcilerCreate_EnsuresReferencesOnCreateError, and holds for the same
// reason.
func TestReconcilerUpdate_EnsuresReferencesOnUpdateError(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	latest, _, _ := resourceMocks()
	// updateResource deep-copies desired and transplants the observed status onto
	// the copy; resourceMocks' DeepCopy returns the receiver, so wire these here.
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	// A partially-updated object handed back alongside a requeue error.
	partial, _, _ := resourceMocks()
	restored, _, _ := resourceMocks()

	updateErr := requeue.NeededAfter(errors.New("still updating"), time.Second)

	inner := &ackmocks.AWSResourceManager{}
	inner.On("Update", ctx, mock.Anything, latest, delta).Return(partial, updateErr)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	rm := &referenceEnsuringRM{AWSResourceManager: inner, returns: restored}

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	out, err := rr.updateResource(ctx, rm, desired, latest)
	require.Error(err)

	require.Len(rm.calls, 1,
		"restoration must run even though Update returned an error")
	require.Same(acktypes.AWSResource(desired), rm.calls[0].from,
		"source must be the declared resource, not the copy handed to Update")
	require.Same(acktypes.AWSResource(partial), rm.calls[0].to)
	require.Same(acktypes.AWSResource(restored), out,
		"the restored object must be what is handed back on the error path")

	// The spec patch is never reached, so the error short-circuit still holds.
	inner.AssertNotCalled(t, "ClearResolvedReferences", mock.Anything)
}

// TestReconcilerUpdate_EnsureReferencesToleratesNilLatest pins the nil guard.
//
// A resource manager is permitted to return (nil, err), and the generated
// EnsureReferences dereferences both objects unconditionally
// (rm.concreteResource(latest).ko), so reaching it with a nil resource would
// panic. The guard in r.ensureReferences is what prevents that, and without a
// test it is the one nil-dereference surface this feature introduces.
func TestReconcilerUpdate_EnsureReferencesToleratesNilLatest(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	delta := ackcompare.NewDelta()
	delta.Add("Spec.A", "val1", "val2")

	desired, _, _ := resourceMocks()
	latest, _, _ := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()

	updateErr := errors.New("update failed outright")

	inner := &ackmocks.AWSResourceManager{}
	// Nothing handed back at all, only an error.
	inner.On("Update", ctx, mock.Anything, latest, delta).Return(nil, updateErr)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	rm := &referenceEnsuringRM{AWSResourceManager: inner}

	rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("Delta", mock.Anything, mock.Anything).Return(delta)

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	// The assertion is that this returns rather than panicking.
	out, err := rr.updateResource(ctx, rm, desired, latest)
	require.Error(err)
	require.True(ackcompare.IsNil(out), "a nil resource must pass straight through")
	require.Empty(rm.calls,
		"the generated method must not be invoked with a nil resource")
}

// TestReconcilerAdopt_DoesNotEnsureReferences pins that AdoptionPolicy_Adopt
// deliberately does NOT restore references.
//
// Under this policy the spec is populated from the observed AWS resource, so a
// declared spec is expected to be replaced rather than preserved, and a declared
// *Ref is replaced along with every other declared field. Singling the reference
// out would make it the one exception.
//
// The behaviour is easy to reintroduce by accident: moving the restoration into
// patchResourceMetadataAndSpec picks this branch up automatically, because its
// patch base is the declared resource. Hence the assertion.
//
// AdoptionPolicy_AdoptOrCreate is different and does preserve references -- see
// TestReconcilerAdoptOrCreate_PreservesReferences.
func TestReconcilerAdopt_DoesNotEnsureReferences(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	adoptionFieldsString := `{"arn": "my-adopt-book-arn"}`
	adoptionFields := map[string]string{"arn": "my-adopt-book-arn"}

	desired, _, metaObj := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})
	desired.On("PopulateResourceFromAnnotation", adoptionFields).Return(nil)

	// What ReadOne hands back: built from the response, nested refs dropped.
	observed, _, observedMetaObj := resourceMocks()
	observed.On("Conditions").Return([]*ackv1alpha1.Condition{})
	observed.On("ReplaceConditions", mock.Anything).Return()
	observed.On("Identifiers").Return(&ackmocks.AWSResourceIdentifiers{})
	observedMetaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})
	// What the generated method returns: the above, with references restored.
	restored, _, _ := resourceMocks()
	restored.On("Conditions").Return([]*ackv1alpha1.Condition{})
	restored.On("ReplaceConditions", mock.Anything).Return()
	restored.On("Identifiers").Return(&ackmocks.AWSResourceIdentifiers{})

	inner := &ackmocks.AWSResourceManager{}
	inner.On("ResolveReferences", ctx, nil, mock.Anything).Return(desired, false, nil)
	inner.On("EnsureTags", ctx, mock.Anything, mock.Anything).Return(nil)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	inner.On("ReadOne", ctx, mock.Anything).Return(observed, nil)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("LateInitialize", ctx, mock.Anything).Return(restored, nil)
	inner.On("IsSynced", ctx, mock.Anything).Return(true, nil)
	rm := &referenceEnsuringRM{AWSResourceManager: inner, returns: restored}

	rmf, rd := managedResourceManagerFactoryMocks(desired, observed)
	rd.On("IsManaged", mock.Anything).Return(false).Once()
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("MarkAdopted", mock.Anything).Return()
	rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	_, err := rr.Sync(ctx, rm, desired)
	require.NoError(err)

	require.Empty(rm.calls,
		"adoption must not restore references; the observed spec is authoritative")

	// The ReadOne-derived object is what gets cleaned and patched, unmodified.
	inner.AssertCalled(t, "ClearResolvedReferences", acktypes.AWSResource(observed))
}

// TestReconcilerAdoptOrCreate_PreservesReferences pins the other half of the
// adoption distinction: AdoptionPolicy_AdoptOrCreate keeps a declared reference,
// where AdoptionPolicy_Adopt replaces it.
//
// It holds for a structural reason rather than because the restoration runs. When
// the resource already exists, this branch marks it managed and adopted and
// requeues; that patch's base is a DeepCopy of its own target, so it carries no
// spec diff. Nothing ever patches the spec with the declared resource as the base,
// so the declared reference in the stored CR is never written over.
//
// Asserted because it is invisible from the call sites: nothing here mentions
// references, and a future change that gave this branch a spec patch against
// `desired` would silently start clobbering them.
func TestReconcilerAdoptOrCreate_PreservesReferences(t *testing.T) {
	require := require.New(t)
	ctx := context.TODO()

	adoptionFieldsString := `{"arn": "my-adopt-book-arn"}`

	desired, _, metaObj := resourceMocks()
	desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
	desired.On("ReplaceConditions", mock.Anything).Return()
	desired.On("PopulateResourceFromAnnotation", map[string]string{
		"arn": "my-adopt-book-arn",
	}).Return(nil)
	metaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})

	// The resource already exists in AWS, so ReadOne succeeds and this becomes an
	// adoption rather than a create.
	observed, _, observedMetaObj := resourceMocks()
	observed.On("Conditions").Return([]*ackv1alpha1.Condition{})
	observed.On("ReplaceConditions", mock.Anything).Return()
	observed.On("Identifiers").Return(&ackmocks.AWSResourceIdentifiers{})
	observedMetaObj.SetAnnotations(map[string]string{
		ackv1alpha1.AnnotationAdoptionPolicy: "adopt-or-create",
		ackv1alpha1.AnnotationAdoptionFields: adoptionFieldsString,
	})

	inner := &ackmocks.AWSResourceManager{}
	inner.On("ResolveReferences", ctx, nil, mock.Anything).Return(desired, false, nil)
	inner.On("EnsureTags", ctx, mock.Anything, mock.Anything).Return(nil)
	inner.On("FilterSystemTags", mock.Anything, mock.Anything)
	inner.On("ReadOne", ctx, mock.Anything).Return(observed, nil)
	inner.On("ClearResolvedReferences", mock.Anything).Return(
		func(r acktypes.AWSResource) acktypes.AWSResource { return r },
	)
	inner.On("IsSynced", ctx, mock.Anything).Return(true, nil)
	rm := &referenceEnsuringRM{AWSResourceManager: inner}

	rmf, rd := managedResourceManagerFactoryMocks(desired, observed)
	rd.On("IsManaged", mock.Anything).Return(false).Once()
	rd.On("IsManaged", mock.Anything).Return(true)
	rd.On("MarkAdopted", mock.Anything).Return()
	rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())

	r, kc, _ := reconcilerMocks(rmf)
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	rr, ok := r.(*resourceReconciler)
	require.True(ok)

	// Requeues so the status is patched; that is this branch's normal outcome.
	_, err := rr.Sync(ctx, rm, desired)
	require.Error(err)

	// No spec patch is taken against the declared resource, so nothing can
	// overwrite a declared reference and no restoration is needed.
	inner.AssertNotCalled(t, "ClearResolvedReferences", acktypes.AWSResource(desired))
	require.Empty(rm.calls,
		"no restoration is needed when the declared spec is never the patch base")
}

// mockStatefulConditions makes the Conditions and ReplaceConditions mocks of
// res behave like a real resource: Conditions returns what ReplaceConditions
// stored last.
func mockStatefulConditions(
	res *ackmocks.AWSResource,
	initial []*ackv1alpha1.Condition,
) {
	state := initial
	res.On("Conditions").Return(func() []*ackv1alpha1.Condition { return state })
	res.On(
		"ReplaceConditions",
		mock.AnythingOfType("[]*v1alpha1.Condition"),
	).Run(func(args mock.Arguments) {
		state = args.Get(0).([]*ackv1alpha1.Condition)
	}).Return()
}

// shutdownReconcilerMocks returns a resourceReconciler whose Reconcile reads
// desired from the API server and syncs it with rm, and the status writer it
// patches the resource status with. The caller mocks the status writer's
// Patch.
func shutdownReconcilerMocks(
	rmf *ackmocks.AWSResourceManagerFactory,
	rd *ackmocks.AWSResourceDescriptor,
	desired *ackmocks.AWSResource,
	rm *ackmocks.AWSResourceManager,
) (*resourceReconciler, *ctrlrtclientmock.SubResourceWriter) {
	ids := &ackmocks.AWSResourceIdentifiers{}
	ids.On("Region").Return(nil)
	ids.On("OwnerAccountID").Return(nil)
	desired.On("Identifiers").Return(ids)
	desired.On("IsBeingDeleted").Return(false)
	rd.On("ResourceFromRuntimeObject", mock.Anything).Return(desired)
	rmf.On("ManagerFor",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Return(rm, nil)

	sc := &ackmocks.ServiceController{}
	sc.On("GetMetadata").Return(acktypes.ServiceControllerMetadata{})
	sc.On("NewAWSConfig",
		mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything,
	).Return(aws.Config{}, nil)

	kc := &ctrlrtclientmock.Client{}
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}
	kc.On("Status").Return(statusWriter)
	apiReader := &ctrlrtclientmock.Reader{}
	apiReader.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	zapOptions := ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}
	fakeLogger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions))
	r := &resourceReconciler{
		reconciler: reconciler{
			kc:        kc,
			apiReader: apiReader,
			sc:        sc,
			log:       fakeLogger,
			cfg:       ackcfg.Config{ResourceTagKeys: []string{}},
			carmCache: ackrtcache.New(fakeLogger, ackrtcache.Config{}, featuregate.FeatureGates{}),
			irsCache:  iamroleselector.NewCache(fakeLogger),
			metrics:   ackmetrics.NewMetrics("bookstore"),
		},
		rmf: rmf,
		rd:  rd,
	}
	return r, statusWriter
}

var shutdownTestRequest = ctrlrt.Request{
	NamespacedName: types.NamespacedName{Namespace: "default", Name: "mybook"},
}

// The controller starts shutting down while ReadOne is in flight. The
// reconciliation keeps its context, finishes, and patches the resource as
// ACK.ResourceSynced=True instead of failing with "context canceled".
func TestReconcile_ShutdownLetsInFlightReconcileFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, shutdown := context.WithCancel(context.Background())
		defer shutdown()

		desired, _, _ := resourceMocks()
		desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
		desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
		latest, latestRTObj, _ := resourceMocks()
		mockStatefulConditions(latest, nil)

		rm := &ackmocks.AWSResourceManager{}
		rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
		rm.On("EnsureTags", mock.Anything, desired, mock.Anything).Return(nil)
		rm.On("ReadOne", mock.Anything, desired).Run(func(args mock.Arguments) {
			ctx := args.Get(0).(context.Context)
			shutdown()
			time.Sleep(time.Second) // the call takes another second
			assert.NoError(t, ctx.Err())
		}).Return(latest, nil)
		rm.On("ClearResolvedReferences", mock.Anything).Return(
			func(r acktypes.AWSResource) acktypes.AWSResource { return r },
		)
		rm.On("LateInitialize", mock.Anything, latest).Return(latest, nil)
		rm.On("IsSynced", mock.Anything, latest).Return(true, nil)
		rm.On("FilterSystemTags", mock.Anything, mock.Anything)

		rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
		rd.On("IsManaged", desired).Return(true)
		rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())

		r, statusWriter := shutdownReconcilerMocks(rmf, rd, desired, rm)
		statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		_, err := r.Reconcile(parent, shutdownTestRequest)
		require.NoError(t, err)

		synced := ackcondition.Synced(latest)
		require.NotNil(t, synced)
		assert.Equal(t, corev1.ConditionTrue, synced.Status)
		assert.Nil(t, ackcondition.Recoverable(latest))
		statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	})
}

// A call that is still in flight when the grace period has passed is canceled,
// and the resource is ACK.ResourceSynced=Unknown with ACK.Recoverable carrying
// the error, as before.
func TestReconcile_ShutdownCancelsReconcileOnceGracePassed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, shutdown := context.WithCancel(context.Background())
		defer shutdown()

		desired, _, _ := resourceMocks()
		desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
		desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
		latest, latestRTObj, _ := resourceMocks()

		rm := &ackmocks.AWSResourceManager{}
		rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
		rm.On("EnsureTags", mock.Anything, desired, mock.Anything).Return(nil)
		rm.On("ReadOne", mock.Anything, desired).Return(
			func(ctx context.Context, _ acktypes.AWSResource) (acktypes.AWSResource, error) {
				shutdown()
				start := time.Now()
				<-ctx.Done() // the call hangs
				assert.Equal(t, shutdownGracePeriod, time.Since(start))
				err := &smithy.OperationError{
					ServiceID:     "IAM",
					OperationName: "GetPolicy",
					Err:           &aws.RequestCanceledError{Err: ctx.Err()},
				}
				// Like a generated resource manager, ReadOne returns the
				// resource with an ACK.Recoverable condition carrying the
				// error.
				message := err.Error()
				mockStatefulConditions(latest, []*ackv1alpha1.Condition{{
					Type:    ackv1alpha1.ConditionTypeRecoverable,
					Status:  corev1.ConditionTrue,
					Message: &message,
				}})
				return latest, err
			},
		)
		rm.On("IsSynced", mock.Anything, latest).Return(true, nil)

		rmf, rd := managedResourceManagerFactoryMocks(desired, latest)
		rd.On("IsManaged", desired).Return(true)

		r, statusWriter := shutdownReconcilerMocks(rmf, rd, desired, rm)
		statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		_, err := r.Reconcile(parent, shutdownTestRequest)
		require.ErrorIs(t, err, context.Canceled)

		synced := ackcondition.Synced(latest)
		require.NotNil(t, synced)
		assert.Equal(t, corev1.ConditionUnknown, synced.Status)
		recoverable := ackcondition.Recoverable(latest)
		require.NotNil(t, recoverable)
		assert.Contains(t, *recoverable.Message, "context canceled")
		statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, latestRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	})
}

// The controller starts shutting down while Create is in flight (the case
// runtime#191 fixed by patching the status of a resource whose Create failed
// with "context canceled"). Create now finishes, and the created resource,
// with its ARN, is patched to the status with the right conditions.
func TestReconcile_ShutdownMidCreateFinishesCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, shutdown := context.WithCancel(context.Background())
		defer shutdown()
		arn := ackv1alpha1.AWSResourceName("mybook-arn")

		desired, _, _ := resourceMocks()
		desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
		desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
		ids := &ackmocks.AWSResourceIdentifiers{}
		ids.On("ARN").Return(&arn)
		created, createdRTObj, _ := resourceMocks()
		created.On("Identifiers").Return(ids)
		mockStatefulConditions(created, nil)
		observed, _, _ := resourceMocks()

		rm := &ackmocks.AWSResourceManager{}
		rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
		rm.On("EnsureTags", mock.Anything, desired, mock.Anything).Return(nil)
		rm.On("ReadOne", mock.Anything, desired).Return(nil, ackerr.NotFound).Once()
		rm.On("Create", mock.Anything, desired).Run(func(args mock.Arguments) {
			ctx := args.Get(0).(context.Context)
			shutdown()
			time.Sleep(time.Second) // the rest of the Create calls
			assert.NoError(t, ctx.Err())
		}).Return(created, nil)
		rm.On("ReadOne", mock.Anything, created).Return(observed, nil)
		rm.On("ClearResolvedReferences", mock.Anything).Return(
			func(r acktypes.AWSResource) acktypes.AWSResource { return r },
		)
		rm.On("LateInitialize", mock.Anything, created).Return(created, nil)
		rm.On("IsSynced", mock.Anything, created).Return(true, nil)
		rm.On("FilterSystemTags", mock.Anything, mock.Anything)

		rmf, rd := managedResourceManagerFactoryMocks(desired, created)
		rd.On("IsManaged", mock.Anything).Return(true)
		rd.On("Delta", mock.Anything, mock.Anything).Return(ackcompare.NewDelta())

		r, statusWriter := shutdownReconcilerMocks(rmf, rd, desired, rm)
		statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		_, err := r.Reconcile(parent, shutdownTestRequest)
		require.NoError(t, err)

		rm.AssertCalled(t, "ReadOne", mock.Anything, created)
		synced := ackcondition.Synced(created)
		require.NotNil(t, synced)
		assert.Equal(t, corev1.ConditionTrue, synced.Status)
		assert.Nil(t, ackcondition.Recoverable(created))
		statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, createdRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
	})
}

// The controller starts shutting down during Create, and the ReadOne after
// Create keeps returning NotFound, as an eventually consistent API can. Once
// the grace period has passed, the retries stop right away instead of waiting
// for the next backoff tick, and the created resource is patched to the status
// before the controller Pod is killed.
func TestReconcile_ShutdownDuringDelayedReadOneAfterCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, shutdown := context.WithCancel(context.Background())
		defer shutdown()
		var shutdownAt, patchedAt time.Time
		arn := ackv1alpha1.AWSResourceName("mybook-arn")

		desired, _, _ := resourceMocks()
		desired.On("ReplaceConditions", []*ackv1alpha1.Condition{}).Return()
		desired.On("Conditions").Return([]*ackv1alpha1.Condition{})
		ids := &ackmocks.AWSResourceIdentifiers{}
		ids.On("ARN").Return(&arn)
		created, createdRTObj, _ := resourceMocks()
		created.On("Identifiers").Return(ids)
		mockStatefulConditions(created, nil)

		rm := &ackmocks.AWSResourceManager{}
		rm.On("ResolveReferences", mock.Anything, mock.Anything, desired).Return(desired, false, nil)
		rm.On("EnsureTags", mock.Anything, desired, mock.Anything).Return(nil)
		rm.On("ReadOne", mock.Anything, desired).Return(nil, ackerr.NotFound).Once()
		rm.On("Create", mock.Anything, desired).Run(func(args mock.Arguments) {
			shutdown()
			shutdownAt = time.Now()
			time.Sleep(time.Second) // the rest of the Create calls
		}).Return(created, nil)
		rm.On("ReadOne", mock.Anything, created).Return(nil, ackerr.NotFound)
		rm.On("ClearResolvedReferences", mock.Anything).Return(
			func(r acktypes.AWSResource) acktypes.AWSResource { return r },
		)
		rm.On("IsSynced", mock.Anything, created).Return(false, nil)
		rm.On("FilterSystemTags", mock.Anything, mock.Anything)

		rmf, rd := managedResourceManagerFactoryMocks(desired, created)
		rd.On("IsManaged", mock.Anything).Return(true)

		r, statusWriter := shutdownReconcilerMocks(rmf, rd, desired, rm)
		statusWriter.On("Patch", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
			patchedAt = time.Now()
		}).Return(nil)
		_, _ = r.Reconcile(parent, shutdownTestRequest)

		statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, createdRTObj, mock.AnythingOfType("*client.mergeFromPatch"))
		assert.Equal(t, shutdownGracePeriod, patchedAt.Sub(shutdownAt))
	})
}
