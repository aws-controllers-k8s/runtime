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
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sobj "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8srtschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	k8sctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ctrlrtzap "sigs.k8s.io/controller-runtime/pkg/log/zap"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"

	apimachineryruntimemock "github.com/aws-controllers-k8s/runtime/mocks/apimachinery/pkg/runtime"
	k8srtschemamocks "github.com/aws-controllers-k8s/runtime/mocks/apimachinery/pkg/runtime/schema"
	ctrlrtclientmock "github.com/aws-controllers-k8s/runtime/mocks/controller-runtime/pkg/client"
	mocks "github.com/aws-controllers-k8s/runtime/mocks/pkg/types"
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

const (
	FieldExportNamespace = "default"
	FieldExportName      = "exportedField"
	SourceResourceName   = "my-book"
)

var (
	BookGVK = k8srtschema.GroupVersionKind{
		Group:   "bookstore.services.k8s.aws",
		Kind:    "Book",
		Version: "v1alpha1",
	}
)

// Helper functions for tests

func mockFieldExportReconciler() (acktypes.FieldExportReconciler, *ctrlrtclientmock.Client, *ctrlrtclientmock.Reader) {
	return mockFieldExportReconcilerWithResourceDescriptor(mockResourceDescriptor())
}

func mockFieldExportReconcilerWithResourceDescriptor(rd *mocks.AWSResourceDescriptor) (acktypes.FieldExportReconciler, *ctrlrtclientmock.Client, *ctrlrtclientmock.Reader) {
	zapOptions := ctrlrtzap.Options{
		Development: true,
		Level:       zapcore.InfoLevel,
	}
	fakeLogger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions))
	cfg := ackcfg.Config{}
	metrics := ackmetrics.NewMetrics("bookstore")

	sc := &mocks.ServiceController{}
	rmfactory := mocks.AWSResourceManagerFactory{}
	rmFactoryMap := make(map[string]acktypes.AWSResourceManagerFactory)
	rmFactoryMap["services.k8s.aws"] = &rmfactory
	sc.On("GetResourceManagerFactories").Return(rmFactoryMap)
	kc := &ctrlrtclientmock.Client{}
	apiReader := &ctrlrtclientmock.Reader{}
	return NewFieldExportReconcilerWithClient(
		sc,
		fakeLogger,
		cfg,
		metrics,
		ackrtcache.Caches{},
		kc,
		apiReader,
	), kc, apiReader
}

func mockResourceDescriptor() *mocks.AWSResourceDescriptor {
	rd := &mocks.AWSResourceDescriptor{}
	rd.On("GroupVersionKind").Return(
		schema.GroupVersionKind{
			Group: "bookstore.services.k8s.aws",
			Kind:  "fakeBook",
		},
	)
	rd.On("EmptyRuntimeObject").Return(
		&fakeBook{},
	)
	return rd
}

func setupMockClientForFieldExport(kc *ctrlrtclientmock.Client, statusWriter *ctrlrtclientmock.SubResourceWriter, ctx context.Context, fieldExport *ackv1alpha1.FieldExport) {
	kc.On("Status").Return(statusWriter)
	statusWriter.On("Patch", withoutCancelContextMatcher, mock.Anything, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
	kc.On("Patch", withoutCancelContextMatcher, mock.Anything, mock.AnythingOfType("*client.mergeFromPatch")).Return(nil)
}

func setupMockApiReaderForFieldExport(apiReader *ctrlrtclientmock.Reader, ctx context.Context, res *mocks.AWSResource) {
	apiReader.On("Get", ctx, types.NamespacedName{
		Namespace: FieldExportNamespace,
		Name:      "fake-export-output",
	}, mock.AnythingOfType("*v1.ConfigMap")).Return(nil)
	apiReader.On("Get", ctx, types.NamespacedName{
		Namespace: FieldExportNamespace,
		Name:      "fake-export-output",
	}, mock.AnythingOfType("*v1.Secret")).Return(nil)
}

func mockDescriptorAndAWSResource() (*mocks.AWSResourceDescriptor, *mocks.AWSResource, *mocks.AWSResource) {
	des := &mocks.AWSResourceDescriptor{}
	emptyRuntimeObject := &ctrlrtclientmock.Object{}
	res := &mocks.AWSResource{}
	resDeepCopy := &mocks.AWSResource{}
	des.On("EmptyRuntimeObject").Return(emptyRuntimeObject)
	des.On("ResourceFromRuntimeObject", emptyRuntimeObject).Return(res)
	return des, res, resDeepCopy
}

func mockManager() *mocks.AWSResourceManager {
	return &mocks.AWSResourceManager{}
}

func setupMockManager(manager *mocks.AWSResourceManager, ctx context.Context, res *mocks.AWSResource) {
	manager.On("ReadOne", ctx, res).Return(res, nil)
}

func setupMockDescriptor(descriptor *mocks.AWSResourceDescriptor, res *mocks.AWSResource) {
	descriptor.On("MarkManaged", res).Run(func(args mock.Arguments) {})
	descriptor.On("MarkAdopted", res).Run(func(args mock.Arguments) {})
}

func strPtr(str string) *string {
	return &str
}

func fieldExportConfigMap(namespace, name string) *ackv1alpha1.FieldExport {
	return fieldExportWithPath(namespace, name, ackv1alpha1.FieldExportOutputTypeConfigMap, ".spec.name")
}

func fieldExportSecret(namespace, name string) *ackv1alpha1.FieldExport {
	return fieldExportWithPath(namespace, name, ackv1alpha1.FieldExportOutputTypeSecret, ".spec.name")
}

func fieldExportWithPath(namespace, name string, kind ackv1alpha1.FieldExportOutputType, path string) *ackv1alpha1.FieldExport {
	return &ackv1alpha1.FieldExport{
		TypeMeta: v1.TypeMeta{},
		ObjectMeta: v1.ObjectMeta{
			Namespace:  namespace,
			Name:       name,
			Finalizers: []string{"finalizers.services.k8s.aws/FieldExport"},
		},
		Spec: ackv1alpha1.FieldExportSpec{
			From: &ackv1alpha1.ResourceFieldSelector{
				Path: &path,
				Resource: ackv1alpha1.NamespacedResource{
					GroupKind: v1.GroupKind{
						Group: BookGVK.Group,
						Kind:  BookGVK.Kind,
					},
					Name: strPtr(SourceResourceName),
				},
			},
			To: &ackv1alpha1.FieldExportTarget{
				Name: strPtr("fake-export-output"),
				Kind: kind,
			},
		},
		Status: ackv1alpha1.FieldExportStatus{},
	}
}

func fieldExportWithKey(namespace, name string, kind ackv1alpha1.FieldExportOutputType, key string) *ackv1alpha1.FieldExport {
	path := ".spec.name"
	return &ackv1alpha1.FieldExport{
		TypeMeta: v1.TypeMeta{},
		ObjectMeta: v1.ObjectMeta{
			Namespace:  namespace,
			Name:       name,
			Finalizers: []string{"finalizers.services.k8s.aws/FieldExport"},
		},
		Spec: ackv1alpha1.FieldExportSpec{
			From: &ackv1alpha1.ResourceFieldSelector{
				Path: &path,
				Resource: ackv1alpha1.NamespacedResource{
					GroupKind: v1.GroupKind{
						Group: BookGVK.Group,
						Kind:  BookGVK.Kind,
					},
					Name: strPtr(SourceResourceName),
				},
			},
			To: &ackv1alpha1.FieldExportTarget{
				Name: strPtr("fake-export-output"),
				Kind: kind,
				Key:  &key,
			},
		},
		Status: ackv1alpha1.FieldExportStatus{},
	}
}

func mockFieldExportList() []ackv1alpha1.FieldExport {
	// Matching cases
	defaultConfigMap := fieldExportConfigMap(FieldExportNamespace, "export-1")
	defaultSecret := fieldExportSecret(FieldExportNamespace, "export-2")

	// Non-matching cases
	differentSourceName := fieldExportConfigMap(FieldExportNamespace, "export-3")
	differentSourceName.Spec.From.Resource.Name = strPtr("some-other-name")
	differentSourceKind := fieldExportConfigMap(FieldExportNamespace, "export-4")
	differentSourceKind.Spec.From.Resource.Kind = "some-other-kind"
	notFinalized := fieldExportConfigMap(FieldExportNamespace, "export-5")
	notFinalized.Finalizers = []string{}

	return []ackv1alpha1.FieldExport{
		*defaultConfigMap,
		*defaultSecret,
		*differentSourceName,
		*differentSourceKind,
		*notFinalized,
	}
}

func setupMockUnstructuredConverter(t *testing.T) {
	t.Cleanup(func() { UnstructuredConverter = k8sruntime.DefaultUnstructuredConverter })
	conv := &apimachineryruntimemock.UnstructuredConverter{}
	conv.On("ToUnstructured", mock.AnythingOfType("*mocks.Object")).Return(
		map[string]interface{}{
			"spec": map[string]interface{}{
				"name":  "test-book-name",
				"other": 1,
			},
			"status": map[string]interface{}{
				"other":  "abc",
				"other2": 3,
			},
		}, nil,
	)
	UnstructuredConverter = conv
}

func mockSourceResource() (
	*mocks.AWSResource, // mocked resource
	*ctrlrtclientmock.Object, // mocked k8s controller-runtime RuntimeObject
	*k8sobj.Unstructured, // NON-mocked k8s apimachinery meta object
) {
	objKind := &k8srtschemamocks.ObjectKind{}
	objKind.On("GroupVersionKind").Return(BookGVK)

	rtObj := &ctrlrtclientmock.Object{}
	rtObj.On("GetObjectKind").Return(objKind)
	rtObj.On("DeepCopyObject").Return(rtObj)

	metaObj := &k8sobj.Unstructured{}
	metaObj.SetAnnotations(map[string]string{})
	metaObj.SetNamespace("default")
	metaObj.SetName("mybook")
	metaObj.SetGeneration(int64(1))

	res := &mocks.AWSResource{}
	res.On("MetaObject").Return(metaObj)
	res.On("RuntimeObject").Return(rtObj)
	res.On("DeepCopy").Return(res)
	// DoNothing on SetStatus call.
	res.On("SetStatus", res).Return()

	return res, rtObj, metaObj
}

//Tests

func TestSync_FailureInParsingQuery(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportWithPath(FieldExportNamespace, FieldExportName, ackv1alpha1.FieldExportOutputTypeConfigMap, "bad-query")
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.NotNil(err)
	require.Equal(ackerr.FieldExportQueryFailed, err)
	assertTerminalCondition(string(corev1.ConditionTrue), require, t, ctx, kc, statusWriter, fieldExport, &latest)
	assertPatchedConfigMap(false, t, ctx, kc)
	assertPatchedSecret(false, t, ctx, kc)
}

func TestSync_FailureInGetField(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportWithPath(FieldExportNamespace, FieldExportName, ackv1alpha1.FieldExportOutputTypeConfigMap, ".doesnt.exist")
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.NotNil(err)
	require.Equal(ackerr.FieldExportPathDoesNotExist.Error(), err.Error())
	assertRecoverableCondition(string(corev1.ConditionTrue), require, t, ctx, kc, statusWriter, fieldExport, &latest)
	assertPatchedConfigMap(false, t, ctx, kc)
	assertPatchedSecret(false, t, ctx, kc)
}

func TestSync_CrossNamespaceTargetNotAllowed(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation; cross-namespace exports are disabled by default
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportConfigMap(FieldExportNamespace, FieldExportName)
	fieldExport.Spec.To.Namespace = strPtr("other-namespace")
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.NotNil(err)
	var terminalErr *ackerr.TerminalError
	require.ErrorAs(err, &terminalErr)
	assertTerminalCondition(string(corev1.ConditionTrue), require, t, ctx, kc, statusWriter, fieldExport, &latest)
	assertPatchedConfigMap(false, t, ctx, kc)
	assertPatchedSecret(false, t, ctx, kc)

	// A terminal error is not requeued
	result, err := r.(*fieldExportReconciler).handleReconcileError(err)
	require.Nil(err)
	require.Equal(ctrlrt.Result{}, result)
}

func TestSync_FailureInPatchConfigMap(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportConfigMap(FieldExportNamespace, FieldExportName)
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	kc.On("Patch", withoutCancelContextMatcher, mock.AnythingOfType("*v1.ConfigMap"), mock.AnythingOfType("*client.mergeFromPatch")).Return(errors.New("patching denied"))

	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.NotNil(err)
	require.Equal("patching denied", err.Error())
	assertRecoverableCondition(string(corev1.ConditionTrue), require, t, ctx, kc, statusWriter, fieldExport, &latest)
	assertPatchedConfigMap(true, t, ctx, kc)
	assertPatchedSecret(false, t, ctx, kc)
}

func TestSync_HappyCaseConfigMap(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportConfigMap(FieldExportNamespace, FieldExportName)
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.Nil(err)
	require.NotNil(latest.Status)
	require.Len(latest.Status.Conditions, 1)
	require.Equal(ackv1alpha1.ConditionTypeReady, latest.Status.Conditions[0].Type)
	require.Equal(corev1.ConditionTrue, latest.Status.Conditions[0].Status)
	assertPatchedConfigMap(true, t, ctx, kc)
	assertPatchedSecret(false, t, ctx, kc)
}

func TestSync_HappyCaseSecret(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportSecret(FieldExportNamespace, FieldExportName)
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.Nil(err)
	require.NotNil(latest.Status)
	require.Len(latest.Status.Conditions, 1)
	require.Equal(ackv1alpha1.ConditionTypeReady, latest.Status.Conditions[0].Type)
	require.Equal(corev1.ConditionTrue, latest.Status.Conditions[0].Status)
	assertPatchedConfigMap(false, t, ctx, kc)
	assertPatchedSecret(true, t, ctx, kc)
}

func TestFilterAllExports_HappyCase(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, _, apiReader := mockFieldExportReconciler()
	ctx := context.TODO()
	mockExports := mockFieldExportList()
	apiReader.On("List", ctx, mock.AnythingOfType("*v1alpha1.FieldExportList"), mock.Anything).Return(nil).
		Run(func(args mock.Arguments) {
			// Replace the field export list argument pointer with our mocks
			list := args.Get(1).(*ackv1alpha1.FieldExportList)
			mockList := ackv1alpha1.FieldExportList{
				Items: mockExports,
			}
			*list = mockList
		})
	gk := schema.GroupKind{
		Group: BookGVK.Group,
		Kind:  BookGVK.Kind,
	}
	sourceNsn := types.NamespacedName{
		Namespace: FieldExportNamespace,
		Name:      SourceResourceName,
	}

	// Call
	exports, err := r.GetFieldExportsForResource(ctx, gk, sourceNsn)

	//Assertions
	require.Nil(err)
	require.EqualValues(exports, mockExports[:2])
}

func TestSync_HappyCaseResourceNoExports(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, _, apiReader := mockFieldExportReconciler()
	ctx := context.TODO()
	mockExports := mockFieldExportList()

	apiReader.On("List", ctx, mock.AnythingOfType("*v1alpha1.FieldExportList"), mock.Anything).Return(nil).
		Run(func(args mock.Arguments) {
			// Replace the field export list argument pointer with our mocks
			list := args.Get(1).(*ackv1alpha1.FieldExportList)
			mockList := ackv1alpha1.FieldExportList{
				Items: mockExports,
			}
			*list = mockList
		})
	gk := schema.GroupKind{
		Group: BookGVK.Group,
		Kind:  BookGVK.Kind,
	}
	sourceNsn := types.NamespacedName{
		Namespace: FieldExportNamespace,
		Name:      "doesnt-exist",
	}

	// Call
	exports, err := r.GetFieldExportsForResource(ctx, gk, sourceNsn)

	//Assertions
	require.Nil(err)
	require.Len(exports, 0)
}

func TestSync_SetKeyNameExplicitly(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportWithKey(FieldExportNamespace, FieldExportName, ackv1alpha1.FieldExportOutputTypeSecret, "new-key")
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.Nil(err)
	require.NotNil(latest.Status)
	require.Len(latest.Status.Conditions, 1)
	require.Equal(ackv1alpha1.ConditionTypeReady, latest.Status.Conditions[0].Type)
	require.Equal(corev1.ConditionTrue, latest.Status.Conditions[0].Status)
	assertPatchedConfigMap(false, t, ctx, kc)
	assertPatchedSecretWithKey(true, t, ctx, kc, "new-key")
}

func TestSync_SetKeyNameExplicitlyWithEmptyString(t *testing.T) {
	// Setup
	require := require.New(t)
	// Mock resource creation
	r, kc, apiReader := mockFieldExportReconciler()
	descriptor, res, _ := mockDescriptorAndAWSResource()
	manager := mockManager()
	fieldExport := fieldExportWithKey(FieldExportNamespace, FieldExportName, ackv1alpha1.FieldExportOutputTypeSecret, "")
	sourceResource, _, _ := mockSourceResource()
	ctx := context.TODO()
	statusWriter := &ctrlrtclientmock.SubResourceWriter{}

	//Mock behavior setup
	setupMockClientForFieldExport(kc, statusWriter, ctx, fieldExport)
	setupMockApiReaderForFieldExport(apiReader, ctx, res)
	setupMockManager(manager, ctx, res)
	setupMockDescriptor(descriptor, res)
	setupMockUnstructuredConverter(t)

	// Call
	latest, err := r.Sync(ctx, sourceResource, *fieldExport)

	//Assertions
	require.Nil(err)
	require.NotNil(latest.Status)
	require.Len(latest.Status.Conditions, 1)
	require.Equal(ackv1alpha1.ConditionTypeReady, latest.Status.Conditions[0].Type)
	require.Equal(corev1.ConditionTrue, latest.Status.Conditions[0].Status)
	assertPatchedConfigMap(false, t, ctx, kc)
	assertPatchedSecret(true, t, ctx, kc)
}

// Assertions

func assertPatchedConfigMap(expected bool, t *testing.T, ctx context.Context, kc *ctrlrtclientmock.Client) {
	dataMatcher := mock.MatchedBy(func(cm *corev1.ConfigMap) bool {
		if cm.Data == nil {
			return false
		}
		key := fmt.Sprintf("%s.%s", FieldExportNamespace, FieldExportName)
		val, ok := cm.Data[key]
		if !ok {
			return false
		}
		return val == "test-book-name"
	})
	if expected {
		kc.AssertCalled(t, "Patch", withoutCancelContextMatcher, dataMatcher, mock.Anything)
	} else {
		kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, dataMatcher, mock.Anything)
	}
}

func assertPatchedSecret(expected bool, t *testing.T, ctx context.Context, kc *ctrlrtclientmock.Client) {
	dataMatcher := mock.MatchedBy(func(cm *corev1.Secret) bool {
		if cm.Data == nil {
			return false
		}
		key := fmt.Sprintf("%s.%s", FieldExportNamespace, FieldExportName)
		val, ok := cm.Data[key]
		if !ok {
			return false
		}
		return bytes.Equal(val, []byte("test-book-name"))
	})
	if expected {
		kc.AssertCalled(t, "Patch", withoutCancelContextMatcher, dataMatcher, mock.Anything)
	} else {
		kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, dataMatcher, mock.Anything)
	}
}

func assertPatchedSecretWithKey(expected bool, t *testing.T, ctx context.Context, kc *ctrlrtclientmock.Client, key string) {
	dataMatcher := mock.MatchedBy(func(cm *corev1.Secret) bool {
		if cm.Data == nil {
			return false
		}
		val, ok := cm.Data[key]
		if !ok {
			return false
		}
		return bytes.Equal(val, []byte("test-book-name"))
	})
	if expected {
		kc.AssertCalled(t, "Patch", withoutCancelContextMatcher, dataMatcher, mock.Anything)
	} else {
		kc.AssertNotCalled(t, "Patch", withoutCancelContextMatcher, dataMatcher, mock.Anything)
	}
}

// assertRecoverableCondition asserts that 'ConditionTypeRecoverable' condition
// is present in the resource's status and that it's value is equal to
// 'conditionStatus' parameter
func assertRecoverableCondition(
	conditionStatus string,
	require *require.Assertions,
	t *testing.T,
	ctx context.Context,
	kc *ctrlrtclientmock.Client,
	statusWriter *ctrlrtclientmock.SubResourceWriter,
	res *ackv1alpha1.FieldExport,
	latest *ackv1alpha1.FieldExport,
) {
	kc.AssertCalled(t, "Status")
	statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, mock.AnythingOfType("*v1alpha1.FieldExport"), mock.AnythingOfType("*client.mergeFromPatch"))
	require.Equal(2, len(latest.Status.Conditions))
	require.Equal(ackv1alpha1.ConditionTypeRecoverable, latest.Status.Conditions[0].Type)
	require.Equal(conditionStatus, string(latest.Status.Conditions[0].Status))
	require.NotEqual(latest.Status.Conditions[0].Message, "")
	require.Equal(ackv1alpha1.ConditionTypeReady, latest.Status.Conditions[1].Type)
	require.Equal(corev1.ConditionFalse, latest.Status.Conditions[1].Status)
	require.Equal(fieldExportReasonExportFailed, *latest.Status.Conditions[1].Reason)
}

// assertTerminalCondition asserts that 'ConditionTypeTerminal' condition
// is present in the resource's status and that it's value is equal to
// 'conditionStatus' parameter
func assertTerminalCondition(
	conditionStatus string,
	require *require.Assertions,
	t *testing.T,
	ctx context.Context,
	kc *ctrlrtclientmock.Client,
	statusWriter *ctrlrtclientmock.SubResourceWriter,
	res *ackv1alpha1.FieldExport,
	latest *ackv1alpha1.FieldExport,
) {
	kc.AssertCalled(t, "Status")
	statusWriter.AssertCalled(t, "Patch", withoutCancelContextMatcher, mock.AnythingOfType("*v1alpha1.FieldExport"), mock.AnythingOfType("*client.mergeFromPatch"))
	require.Equal(2, len(latest.Status.Conditions))
	require.Equal(ackv1alpha1.ConditionTypeTerminal, latest.Status.Conditions[0].Type)
	require.Equal(conditionStatus, string(latest.Status.Conditions[0].Status))
	require.NotEqual(latest.Status.Conditions[0].Message, "")
	require.Equal(ackv1alpha1.ConditionTypeReady, latest.Status.Conditions[1].Type)
	require.Equal(corev1.ConditionFalse, latest.Status.Conditions[1].Status)
	require.Equal(fieldExportReasonExportFailed, *latest.Status.Conditions[1].Reason)
}

// fieldExportEnv is a FieldExport reconciler, and one for Books, on a fake
// API server that stores a ConfigMap to export to.
type fieldExportEnv struct {
	fe  acktypes.FieldExportReconciler
	res acktypes.FieldExportReconciler
	kc  client.Client
}

func newFieldExportEnv(t *testing.T, objs ...client.Object) *fieldExportEnv {
	t.Helper()
	scheme := k8sruntime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, ackv1alpha1.AddToScheme(scheme))
	cm := &corev1.ConfigMap{ObjectMeta: v1.ObjectMeta{Namespace: bookNamespace, Name: "exports"}}
	status := &k8sobj.Unstructured{}
	status.SetGroupVersionKind(bookGVK)
	kc := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append(objs, cm)...).
		WithStatusSubresource(&ackv1alpha1.FieldExport{}, status).
		Build()
	rd := &fakeDescriptor{}
	sc := &fakeServiceController{rmfs: map[string]acktypes.AWSResourceManagerFactory{
		bookGVK.GroupKind().String(): &fakeFactory{rd: rd},
	}}
	log := ctrlrtzap.New(ctrlrtzap.UseDevMode(true))
	metrics := ackmetrics.NewMetrics("bookstore")
	return &fieldExportEnv{
		fe:  NewFieldExportReconcilerWithClient(sc, log, ackcfg.Config{}, metrics, ackrtcache.Caches{}, kc, kc),
		res: NewFieldExportResourceReconcilerWithClient(sc, log, ackcfg.Config{}, metrics, ackrtcache.Caches{}, kc, kc, rd),
		kc:  kc,
	}
}

func (e *fieldExportEnv) exported(t *testing.T) map[string]string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	require.NoError(t, e.kc.Get(context.Background(), types.NamespacedName{Namespace: bookNamespace, Name: "exports"}, cm))
	return cm.Data
}

func (e *fieldExportEnv) fieldExport(t *testing.T) *ackv1alpha1.FieldExport {
	t.Helper()
	fe := &ackv1alpha1.FieldExport{}
	err := e.kc.Get(context.Background(), types.NamespacedName{Namespace: bookNamespace, Name: "export"}, fe)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return fe
}

func TestFieldExportReconcile(t *testing.T) {
	export := func(opts ...func(*ackv1alpha1.FieldExport)) *ackv1alpha1.FieldExport {
		path := ".spec.title"
		fe := &ackv1alpha1.FieldExport{
			ObjectMeta: v1.ObjectMeta{Namespace: bookNamespace, Name: "export"},
			Spec: ackv1alpha1.FieldExportSpec{
				From: &ackv1alpha1.ResourceFieldSelector{
					Path: &path,
					Resource: ackv1alpha1.NamespacedResource{
						GroupKind: v1.GroupKind{Group: bookGVK.Group, Kind: bookGVK.Kind},
						Name:      strPtr(bookName),
					},
				},
				To: &ackv1alpha1.FieldExportTarget{Name: strPtr("exports"), Kind: ackv1alpha1.FieldExportOutputTypeConfigMap},
			},
		}
		for _, opt := range opts {
			opt(fe)
		}
		return fe
	}
	managedExport := func(fe *ackv1alpha1.FieldExport) { fe.Finalizers = []string{fieldExportFinalizerString} }
	fromKind := func(group, kind string) func(*ackv1alpha1.FieldExport) {
		return func(fe *ackv1alpha1.FieldExport) {
			fe.Spec.From.Resource.GroupKind = v1.GroupKind{Group: group, Kind: kind}
		}
	}
	syncedBook := func(synced corev1.ConditionStatus) client.Object {
		return newBook(withSpec("title", "dune"), withConditions(&ackv1alpha1.Condition{
			Type: ackv1alpha1.ConditionTypeResourceSynced, Status: synced,
		})).RuntimeObject()
	}
	exportedTitle := map[string]string{bookNamespace + ".export": "dune"}

	for _, tc := range []struct {
		name string
		objs []client.Object
		// source reconciles the Book instead of the FieldExport.
		source       bool
		wantErr      error
		wantExported map[string]string
		wantManaged  *bool
	}{
		{name: "a FieldExport that is gone is ignored"},
		{
			name: "a FieldExport being deleted is released",
			objs: []client.Object{export(managedExport, func(fe *ackv1alpha1.FieldExport) {
				now := v1.Now()
				fe.DeletionTimestamp = &now
			})},
		},
		{
			name:        "a FieldExport from another service is left alone",
			objs:        []client.Object{export(fromKind("s3.services.k8s.aws", "Bucket"))},
			wantManaged: ptr.To(false),
		},
		{
			name:        "a FieldExport from a kind the controller does not manage is an error",
			objs:        []client.Object{export(fromKind(bookGVK.Group, "Shelf"))},
			wantErr:     ackerr.ResourceManagerFactoryNotFound,
			wantManaged: ptr.To(true),
		},
		{
			name:        "a FieldExport whose source is gone waits for it",
			objs:        []client.Object{export()},
			wantManaged: ptr.To(true),
		},
		{
			name:        "a FieldExport whose source is not synced waits for it",
			objs:        []client.Object{export(), syncedBook(corev1.ConditionFalse)},
			wantManaged: ptr.To(true),
		},
		{
			name:         "a FieldExport exports the field of its synced source",
			objs:         []client.Object{export(), syncedBook(corev1.ConditionTrue)},
			wantExported: exportedTitle,
			wantManaged:  ptr.To(true),
		},
		{name: "a source that is gone is ignored", source: true},
		{
			name:   "a source that is not synced is ignored",
			source: true,
			objs:   []client.Object{export(managedExport), syncedBook(corev1.ConditionFalse)},
		},
		{
			name:         "a synced source is exported by its managed FieldExports",
			source:       true,
			objs:         []client.Object{export(managedExport), syncedBook(corev1.ConditionTrue)},
			wantExported: exportedTitle,
		},
		{
			name:   "an unmanaged FieldExport is not exported",
			source: true,
			objs:   []client.Object{export(), syncedBook(corev1.ConditionTrue)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFieldExportEnv(t, tc.objs...)
			r, req := env.fe, ctrlrt.Request{NamespacedName: types.NamespacedName{Namespace: bookNamespace, Name: "export"}}
			if tc.source {
				r, req = env.res, bookRequest
			}

			_, err := r.Reconcile(context.Background(), req)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantExported, env.exported(t))
			if tc.wantManaged != nil {
				fe := env.fieldExport(t)
				require.NotNil(t, fe)
				assert.Equal(t, *tc.wantManaged, k8sctrlutil.ContainsFinalizer(fe, fieldExportFinalizerString))
			}
		})
	}
}

// exportEnv runs both FieldExport reconcilers against a fake API server.
type exportEnv struct {
	fe  acktypes.FieldExportReconciler
	res acktypes.FieldExportReconciler
	kc  client.Client
}

func newExportEnv(t *testing.T, crossNS bool, objs ...client.Object) *exportEnv {
	t.Helper()
	scheme := k8sruntime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, ackv1alpha1.AddToScheme(scheme))
	status := &k8sobj.Unstructured{}
	status.SetGroupVersionKind(bookGVK)
	kc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&ackv1alpha1.FieldExport{}, status).Build()
	rd := &fakeDescriptor{}
	sc := &fakeServiceController{rmfs: map[string]acktypes.AWSResourceManagerFactory{
		bookGVK.GroupKind().String(): &fakeFactory{rd: rd},
	}}
	cfg := ackcfg.Config{EnableCrossNamespace: crossNS}
	log := ctrlrtzap.New()
	metrics := ackmetrics.NewMetrics("bookstore")
	return &exportEnv{
		fe:  NewFieldExportReconcilerWithClient(sc, log, cfg, metrics, ackrtcache.Caches{}, kc, kc),
		res: NewFieldExportResourceReconcilerWithClient(sc, log, cfg, metrics, ackrtcache.Caches{}, kc, kc, rd),
		kc:  kc,
	}
}

type exportOpt func(*ackv1alpha1.FieldExport)

func exportOf(name, path string, kind ackv1alpha1.FieldExportOutputType, opts ...exportOpt) *ackv1alpha1.FieldExport {
	fe := &ackv1alpha1.FieldExport{
		ObjectMeta: v1.ObjectMeta{Namespace: bookNamespace, Name: name, UID: types.UID(name + "-uid")},
		Spec: ackv1alpha1.FieldExportSpec{
			From: &ackv1alpha1.ResourceFieldSelector{Path: &path, Resource: ackv1alpha1.NamespacedResource{
				GroupKind: v1.GroupKind{Group: bookGVK.Group, Kind: bookGVK.Kind}, Name: strPtr(bookName)}},
			To: &ackv1alpha1.FieldExportTarget{Name: strPtr("target"), Kind: kind},
		},
	}
	for _, o := range opts {
		o(fe)
	}
	return fe
}

func exportManaged(fe *ackv1alpha1.FieldExport) { fe.Finalizers = []string{fieldExportFinalizerString} }
func exportTarget(n string) exportOpt {
	return func(fe *ackv1alpha1.FieldExport) { fe.Spec.To.Name = &n }
}
func exportTargetNS(ns string) exportOpt {
	return func(fe *ackv1alpha1.FieldExport) { fe.Spec.To.Namespace = &ns }
}
func exportKey(k string) exportOpt { return func(fe *ackv1alpha1.FieldExport) { fe.Spec.To.Key = &k } }

func syncedBookObj(opts ...bookOption) client.Object {
	opts = append(opts, withConditions(&ackv1alpha1.Condition{
		Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionTrue}))
	return newBook(opts...).RuntimeObject()
}

func targetConfigMap(ns string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: v1.ObjectMeta{Namespace: ns, Name: "target"}}
}

func (e *exportEnv) configMapData(t *testing.T, ns string) map[string]string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	require.NoError(t, e.kc.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "target"}, cm))
	return cm.Data
}

func (e *exportEnv) export(t *testing.T, name string) *ackv1alpha1.FieldExport {
	t.Helper()
	fe := &ackv1alpha1.FieldExport{}
	require.NoError(t, e.kc.Get(context.Background(), types.NamespacedName{Namespace: bookNamespace, Name: name}, fe))
	return fe
}

func exportRequest(name string) ctrlrt.Request {
	return ctrlrt.Request{NamespacedName: types.NamespacedName{Namespace: bookNamespace, Name: name}}
}

func exportCondition(fe *ackv1alpha1.FieldExport, typ ackv1alpha1.ConditionType) *ackv1alpha1.Condition {
	for _, c := range fe.Status.Conditions {
		if c.Type == typ {
			return c
		}
	}
	return nil
}

func TestFieldExportSourceReconcileSyncsEveryExport(t *testing.T) {
	cmExport := ackv1alpha1.FieldExportOutputType(ackv1alpha1.FieldExportOutputTypeConfigMap)
	for _, tc := range []struct {
		name            string
		objs            []client.Object
		wantErrContains []string
		wantExported    map[string]string
		wantConditions  map[string]ackv1alpha1.ConditionType
	}{
		{
			name: "a failing export does not block its siblings",
			objs: []client.Object{
				exportOf("a-bad", ".spec.title", cmExport, exportManaged, exportTarget("missing")),
				exportOf("b-good", ".spec.title", cmExport, exportManaged),
			},
			wantErrContains: []string{`"missing" not found`},
			wantExported:    map[string]string{"default.b-good": "dune"},
			wantConditions:  map[string]ackv1alpha1.ConditionType{"a-bad": ackv1alpha1.ConditionTypeRecoverable},
		},
		{
			name: "errors of every failing export are returned",
			objs: []client.Object{
				exportOf("a-bad", ".spec.title", cmExport, exportManaged, exportTarget("missing-1")),
				exportOf("b-bad", ".spec.title", cmExport, exportManaged, exportTarget("missing-2")),
			},
			wantErrContains: []string{`"missing-1" not found`, `"missing-2" not found`},
		},
		{
			name: "a terminal export does not block its siblings and is not returned",
			objs: []client.Object{
				targetConfigMap("other"),
				exportOf("a-xns", ".spec.title", cmExport, exportManaged, exportTargetNS("other")),
				exportOf("b-good", ".spec.title", cmExport, exportManaged),
			},
			wantExported:   map[string]string{"default.b-good": "dune"},
			wantConditions: map[string]ackv1alpha1.ConditionType{"a-xns": ackv1alpha1.ConditionTypeTerminal},
		},
		{
			name: "an export being deleted is skipped",
			objs: []client.Object{exportOf("export", ".spec.title", cmExport, exportManaged, func(fe *ackv1alpha1.FieldExport) {
				now := v1.Now()
				fe.DeletionTimestamp = &now
			})},
		},
		{
			name: "an export of the same kind from another API group is skipped",
			objs: []client.Object{exportOf("export", ".spec.title", cmExport, exportManaged, func(fe *ackv1alpha1.FieldExport) {
				fe.Spec.From.Resource.Group = "library.services.k8s.aws"
			})},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := append([]client.Object{syncedBookObj(withSpec("title", "dune")), targetConfigMap(bookNamespace)}, tc.objs...)
			env := newExportEnv(t, false, objs...)

			res, err := env.res.Reconcile(context.Background(), bookRequest)

			if len(tc.wantErrContains) > 0 {
				require.Error(t, err)
				for _, s := range tc.wantErrContains {
					assert.Contains(t, err.Error(), s)
				}
			} else {
				require.NoError(t, err)
				assert.Zero(t, res)
			}
			assert.Equal(t, tc.wantExported, env.configMapData(t, bookNamespace))
			for name, typ := range tc.wantConditions {
				c := exportCondition(env.export(t, name), typ)
				require.NotNil(t, c, "%s has no %s condition", name, typ)
				assert.Equal(t, corev1.ConditionTrue, c.Status)
			}
		})
	}
}

func TestGetFieldExportsForResource_MatchesGroup(t *testing.T) {
	cmExport := ackv1alpha1.FieldExportOutputType(ackv1alpha1.FieldExportOutputTypeConfigMap)
	otherGroup := exportOf("other-group", ".spec.title", cmExport, exportManaged, func(fe *ackv1alpha1.FieldExport) {
		fe.Spec.From.Resource.Group = "library.services.k8s.aws"
	})
	env := newExportEnv(t, false, otherGroup, exportOf("same-group", ".spec.title", cmExport, exportManaged))

	exports, err := env.res.GetFieldExportsForResource(context.Background(), bookGVK.GroupKind(), bookRequest.NamespacedName)

	require.NoError(t, err)
	require.Len(t, exports, 1)
	assert.Equal(t, "same-group", exports[0].Name)
}

func TestFieldExportPathValues(t *testing.T) {
	book := syncedBookObj(
		withSpec("title", "dune"), withSpec("pages", int64(412)), withSpec("inPrint", true),
		withSpec("price", 9.5), withSpec("weight", 1e21), withSpec("tags", []interface{}{"scifi"}),
		withSpec("author", map[string]interface{}{"name": "herbert"}),
	)
	for _, tc := range []struct {
		name         string
		path         string
		queryTimeout time.Duration
		want         string
		wantCond     ackv1alpha1.ConditionType
		wantMessage  string
		wantResult   ctrlrt.Result
	}{
		{name: "string", path: ".spec.title", want: "dune"},
		{name: "integer", path: ".spec.pages", want: "412"},
		{name: "boolean", path: ".spec.inPrint", want: "true"},
		{name: "float", path: ".spec.price", want: "9.5"},
		{name: "large float is not in exponent form", path: ".spec.weight", want: "1000000000000000000000"},
		{name: "array element", path: ".spec.tags[0]", want: "scifi"},
		{
			name: "array is an unsupported type", path: ".spec.tags",
			wantCond: ackv1alpha1.ConditionTypeTerminal, wantMessage: errFieldExportUnsupportedType.Error(),
		},
		{
			name: "object is an unsupported type", path: ".spec.author",
			wantCond: ackv1alpha1.ConditionTypeTerminal, wantMessage: errFieldExportUnsupportedType.Error(),
		},
		{
			name: "missing path is retried", path: ".spec.missing",
			wantCond: ackv1alpha1.ConditionTypeRecoverable, wantMessage: ackerr.FieldExportPathDoesNotExist.Error(),
			wantResult: ctrlrt.Result{RequeueAfter: requeue.DefaultRequeueAfterDuration},
		},
		{
			name: "query that runs too long is terminal", path: "last(range(1000000000)) | tostring",
			queryTimeout: 50 * time.Millisecond,
			wantCond:     ackv1alpha1.ConditionTypeTerminal, wantMessage: "did not finish within 50ms",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.queryTimeout != 0 {
				orig := fieldExportQueryTimeout
				fieldExportQueryTimeout = tc.queryTimeout
				t.Cleanup(func() { fieldExportQueryTimeout = orig })
			}
			env := newExportEnv(t, false, book, targetConfigMap(bookNamespace),
				exportOf("export", tc.path, ackv1alpha1.FieldExportOutputTypeConfigMap))

			res, err := env.fe.Reconcile(context.Background(), exportRequest("export"))

			require.NoError(t, err)
			assert.Equal(t, tc.wantResult, res)
			fe := env.export(t, "export")
			if tc.wantCond == "" {
				assert.Equal(t, map[string]string{"default.export": tc.want}, env.configMapData(t, bookNamespace))
				return
			}
			assert.Empty(t, env.configMapData(t, bookNamespace))
			c := exportCondition(fe, tc.wantCond)
			require.NotNil(t, c)
			assert.Contains(t, *c.Message, tc.wantMessage)
		})
	}
}

func TestFieldExportReadyCondition(t *testing.T) {
	cmExport := ackv1alpha1.FieldExportOutputType(ackv1alpha1.FieldExportOutputTypeConfigMap)
	for _, tc := range []struct {
		name       string
		objs       []client.Object
		wantStatus corev1.ConditionStatus
		wantReason string
	}{
		{
			name:       "successful export",
			objs:       []client.Object{syncedBookObj(withSpec("title", "dune")), targetConfigMap(bookNamespace)},
			wantStatus: corev1.ConditionTrue,
		},
		{
			name:       "source missing",
			objs:       []client.Object{targetConfigMap(bookNamespace)},
			wantStatus: corev1.ConditionFalse, wantReason: fieldExportReasonSourceNotFound,
		},
		{
			name:       "source not synced",
			objs:       []client.Object{newBook(withSpec("title", "dune")).RuntimeObject(), targetConfigMap(bookNamespace)},
			wantStatus: corev1.ConditionFalse, wantReason: fieldExportReasonSourceNotSynced,
		},
		{
			name:       "export fails",
			objs:       []client.Object{syncedBookObj(withSpec("title", "dune"))},
			wantStatus: corev1.ConditionFalse, wantReason: fieldExportReasonExportFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newExportEnv(t, false, append(tc.objs, exportOf("export", ".spec.title", cmExport))...)

			_, _ = env.fe.Reconcile(context.Background(), exportRequest("export"))

			c := exportCondition(env.export(t, "export"), ackv1alpha1.ConditionTypeReady)
			require.NotNil(t, c)
			assert.Equal(t, tc.wantStatus, c.Status)
			if tc.wantReason == "" {
				assert.Nil(t, c.Reason)
				return
			}
			require.NotNil(t, c.Reason)
			assert.Equal(t, tc.wantReason, *c.Reason)
			require.NotNil(t, c.Message)
		})
	}
}

func TestFieldExportReconcile_NoResourceManagerFactories(t *testing.T) {
	scheme := k8sruntime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, ackv1alpha1.AddToScheme(scheme))
	kc := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(exportOf("export", ".spec.title", ackv1alpha1.FieldExportOutputTypeConfigMap)).Build()
	sc := &fakeServiceController{rmfs: map[string]acktypes.AWSResourceManagerFactory{}}
	r := NewFieldExportReconcilerWithClient(sc, ctrlrtzap.New(), ackcfg.Config{}, ackmetrics.NewMetrics("bookstore"), ackrtcache.Caches{}, kc, kc)

	require.NotPanics(t, func() {
		_, err := r.Reconcile(context.Background(), exportRequest("export"))
		require.ErrorIs(t, err, errNoResourceManagerFactories)
	})
}
