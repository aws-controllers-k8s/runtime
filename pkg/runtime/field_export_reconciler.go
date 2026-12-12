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
	stderrors "errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	jq "github.com/itchyny/gojq"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	k8sctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

const (
	fieldExportFinalizerString = "finalizers.services.k8s.aws/FieldExport"

	fieldExportReasonSourceNotFound  = "SourceNotFound"
	fieldExportReasonSourceNotSynced = "SourceNotSynced"
	fieldExportReasonExportFailed    = "ExportFailed"
)

var (
	// fieldExportQueryTimeout bounds a single jq evaluation; a var so tests can shorten it.
	fieldExportQueryTimeout = 3 * time.Second

	errFieldExportUnsupportedType = fmt.Errorf(
		"path resolves to an unsupported type; only string, number and boolean values can be exported")
	errNoResourceManagerFactories = fmt.Errorf(
		"service controller has no resource manager factories; cannot reconcile FieldExport")
)

// Localise the global to make it easier to mock
var (
	UnstructuredConverter runtime.UnstructuredConverter = runtime.DefaultUnstructuredConverter
)

// fieldExportReconciler is responsible for reconciling the state of any field
// export CRs that target resources supported by the current controller.
// It implements the upstream controller-runtime `Reconciler` interface.
type fieldExportReconciler struct {
	reconciler
}

// NewFieldExportReconcilerForFieldExport returns a new FieldExportReconciler object
func NewFieldExportReconcilerForFieldExport(
	sc acktypes.ServiceController,
	log logr.Logger,
	cfg ackcfg.Config,
	metrics *ackmetrics.Metrics,
	cache ackrtcache.Caches,
) acktypes.FieldExportReconciler {
	return NewFieldExportReconcilerWithClient(sc, log, cfg, metrics, cache, nil, nil)
}

// NewFieldExportReconcilerWithClient returns a new FieldExportReconciler object with
// specified k8s client and Reader. Currently this function is used for testing
// purpose only because "FieldExportReconciler" struct is not available outside
// 'runtime' package for dependency injection.
func NewFieldExportReconcilerWithClient(
	sc acktypes.ServiceController,
	log logr.Logger,
	cfg ackcfg.Config,
	metrics *ackmetrics.Metrics,
	cache ackrtcache.Caches,
	kc client.Client,
	apiReader client.Reader,
) acktypes.FieldExportReconciler {
	return &fieldExportReconciler{
		reconciler: reconciler{
			sc:        sc,
			log:       log.WithName("field-export-reconciler"),
			cfg:       cfg,
			metrics:   metrics,
			carmCache: cache,
			kc:        kc,
			apiReader: apiReader,
		},
	}
}

// BindControllerManager sets up the FieldExportReconciler with an instance of
// an upstream controller-runtime.Manager, watching for changes in `FieldExport`
// CRs
func (r *fieldExportReconciler) BindControllerManager(mgr ctrlrt.Manager) error {
	r.kc = mgr.GetClient()
	r.apiReader = mgr.GetAPIReader()

	return ctrlrt.NewControllerManagedBy(
		mgr,
	).For(
		// Read only field export objects
		&ackv1alpha1.FieldExport{},
	).WithEventFilter(
		predicate.GenerationChangedPredicate{},
	).Complete(r)
}

// Reconcile implements `controller-runtime.Reconciler` and handles reconciling
// a `FieldExport` CRUD request
func (r *fieldExportReconciler) Reconcile(ctx context.Context, req ctrlrt.Request) (ctrlrt.Result, error) {
	return r.handleReconcileError(r.reconcileFieldExport(ctx, req))
}

// Sync will attempt to take the exported field value from the source ACK
// resource and write it into the destination field export output type.
func (r *fieldExportReconciler) Sync(
	ctx context.Context,
	from acktypes.AWSResource,
	desired ackv1alpha1.FieldExport,
) (ackv1alpha1.FieldExport, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.Sync")
	defer exit(err)

	latest := desired.DeepCopy()

	r.resetConditions(ctx, &desired)
	defer func() {
		r.patchResourceStatus(ctx, &desired, latest)
	}()

	// Validate cross-namespace access for the field export target
	resolvedNamespace, _, nsErr := r.validateFieldExportNamespace(&desired)
	if nsErr != nil {
		return desired, r.onError(ctx, &desired, ackerr.NewTerminalError(nsErr))
	}
	// Get the field from the resource
	value, err := r.getSourcePathFromResource(ctx, from, *desired.Spec.From.Path)
	if err != nil {
		return desired, r.onError(ctx, &desired, err)
	} else if value == nil {
		return desired, r.onError(ctx, &desired, requeue.NeededAfter(
			ackerr.FieldExportPathDoesNotExist, requeue.DefaultRequeueAfterDuration))
	}

	switch desired.Spec.To.Kind {
	case ackv1alpha1.FieldExportOutputTypeConfigMap:
		if err = r.writeToConfigMap(ctx, *value, &desired, resolvedNamespace); err != nil {
			return desired, r.onError(ctx, &desired, err)
		}
	case ackv1alpha1.FieldExportOutputTypeSecret:
		if err = r.writeToSecret(ctx, *value, &desired, resolvedNamespace); err != nil {
			return desired, r.onError(ctx, &desired, err)
		}
	}

	// Don't attempt to patch conditions again, directly return result of
	// 'r.onSuccess'
	return desired, r.onSuccess(ctx, &desired)
}

func (r *fieldExportReconciler) GetFieldExportsForResource(
	ctx context.Context,
	gk schema.GroupKind,
	nsn types.NamespacedName,
) ([]ackv1alpha1.FieldExport, error) {
	listed := &ackv1alpha1.FieldExportList{}
	opts := []client.ListOption{
		client.InNamespace(nsn.Namespace),
	}
	if err := r.apiReader.List(ctx, listed, opts...); err != nil {
		return []ackv1alpha1.FieldExport{}, err
	}

	exports := []ackv1alpha1.FieldExport{}
	for _, export := range listed.Items {
		// Ensure we are working with managed exports
		if !k8sctrlutil.ContainsFinalizer(&export, fieldExportFinalizerString) {
			continue
		}

		// Check the reference matches our source resource
		if !strings.EqualFold(export.Spec.From.Resource.Group, gk.Group) ||
			!strings.EqualFold(export.Spec.From.Resource.Kind, gk.Kind) ||
			!strings.EqualFold(*export.Spec.From.Resource.Name, nsn.Name) {
			continue
		}

		exports = append(exports, export)
	}

	return exports, nil
}

// reconcileFieldExport handles updates to `FieldExport` resources
func (r *fieldExportReconciler) reconcileFieldExport(ctx context.Context, req ctrlrt.Request) error {
	feObject, err := r.getFieldExport(ctx, req)
	if err != nil {
		return client.IgnoreNotFound(err)
	}

	sourceGK := feObject.Spec.From.Resource.GroupKind
	sourceName := types.NamespacedName{
		Name: *feObject.Spec.From.Resource.Name,
		// We only support pulling from resources in
		// the same namespace
		Namespace: req.Namespace,
	}

	if feObject.DeletionTimestamp != nil {
		return r.cleanup(ctx, feObject)
	}

	// Check if the target API group matches with the controller
	var controllerRMF acktypes.AWSResourceManagerFactory
	for _, v := range r.sc.GetResourceManagerFactories() {
		controllerRMF = v
		break
	}
	if ackcompare.IsNil(controllerRMF) {
		return errNoResourceManagerFactories
	}
	if sourceGK.Group != controllerRMF.ResourceDescriptor().GroupVersionKind().Group {
		ackrtlog.DebugFieldExport(r.log, feObject, "target resource API group is not of this service. no-op")
		return nil
	}

	if err := r.markManaged(ctx, feObject); err != nil {
		return err
	}

	// Look up the rmf for the given target resource GVK
	rmf, ok := (r.sc.GetResourceManagerFactories())[sourceGK.String()]
	if !ok {
		return ackerr.ResourceManagerFactoryNotFound
	}

	sourceObject, err := r.getSourceResource(ctx, rmf.ResourceDescriptor(), sourceName)
	if err != nil {
		r.onSourceUnavailable(ctx, feObject, sourceGK.Kind, sourceName, err)
		if client.IgnoreNotFound(err) != nil {
			return requeue.None(err)
		}
		return nil
	}

	// Attempt an initial export
	_, err = r.Sync(ctx, sourceObject, *feObject)
	return err
}

// onSourceUnavailable records why the FieldExport's source cannot be exported.
func (r *fieldExportReconciler) onSourceUnavailable(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
	kind string,
	name types.NamespacedName,
	err error,
) {
	base := res.DeepCopy()
	r.resetConditions(ctx, res)
	reason := fieldExportReasonExportFailed
	msg := err.Error()
	switch {
	case apierrors.IsNotFound(err):
		reason = fieldExportReasonSourceNotFound
		msg = fmt.Sprintf("source %s %s not found", kind, name)
	case stderrors.Is(err, ackerr.FieldExportResourceNotSynced):
		reason = fieldExportReasonSourceNotSynced
		msg = fmt.Sprintf("source %s %s is not synced yet", kind, name)
	}
	setFieldExportReady(res, corev1.ConditionFalse, reason, msg)
	_ = r.patchResourceStatus(ctx, res, base)
}

// validateFieldExportNamespace checks whether the field export target namespace
// is allowed given the current cross-namespace flag setting.
func (r *fieldExportReconciler) validateFieldExportNamespace(
	desired *ackv1alpha1.FieldExport,
) (string, bool, error) {
	targetNamespace := r.getTargetNamespace(desired)
	targetName := ""
	if desired.Spec.To != nil && desired.Spec.To.Name != nil {
		targetName = *desired.Spec.To.Name
	}

	return ValidateCrossNamespaceReferenceString(
		r.cfg.EnableCrossNamespace,
		desired.Namespace,
		targetNamespace,
		targetName,
	)
}

// getTargetNamespace returns the target namespace for the field export write.
// If Spec.To.Namespace is set, it returns that value; otherwise it returns
// the FieldExport's own namespace.
func (r *fieldExportReconciler) getTargetNamespace(
	desired *ackv1alpha1.FieldExport,
) string {
	if desired.Spec.To != nil && desired.Spec.To.Namespace != nil && *desired.Spec.To.Namespace != "" {
		return *desired.Spec.To.Namespace
	}
	return desired.Namespace
}

// cleanup removes the finalizer from FieldExport so that k8s object can
// be deleted.
func (r *fieldExportReconciler) cleanup(
	ctx context.Context,
	current *ackv1alpha1.FieldExport,
) error {
	if err := r.markUnmanaged(ctx, current); err != nil {
		return err
	}

	return nil
}

// getFieldExport returns a FieldExport representing the requested Kubernetes
// namespaced object
func (r *fieldExportReconciler) getFieldExport(
	ctx context.Context,
	req ctrlrt.Request,
) (*ackv1alpha1.FieldExport, error) {
	ro := &ackv1alpha1.FieldExport{}
	// Here we use k8s APIReader to read the k8s object by making the
	// direct call to k8s apiserver instead of using k8sClient.
	// The reason is that k8sClient uses a cache and sometimes k8sClient can
	// return stale copy of object.
	// It is okay to make direct call to k8s apiserver because we are only
	// making single read call for complete reconciler loop.
	// See following issue for more details:
	// https://github.com/aws-controllers-k8s/community/issues/894
	if err := r.apiReader.Get(ctx, req.NamespacedName, ro); err != nil {
		return nil, err
	}
	return ro, nil
}

// getSourceResource returns an ACK resource given a resource descriptor
// and its respective namespaced name.
func (r *fieldExportReconciler) getSourceResource(
	ctx context.Context,
	rd acktypes.AWSResourceDescriptor,
	name types.NamespacedName,
) (acktypes.AWSResource, error) {
	obj := rd.EmptyRuntimeObject()
	if err := r.apiReader.Get(ctx, name, obj); err != nil {
		return nil, err
	}
	res := rd.ResourceFromRuntimeObject(obj)

	// Ensure our current object is synced
	if synced := ackcondition.Synced(res); synced == nil || synced.Status != corev1.ConditionTrue {
		return nil, ackerr.FieldExportResourceNotSynced
	}

	return res, nil
}

// getSourcePathFromResource returns the value from the resource as referenced
// by the given path. This method currently only supports a single field, and
// will return the first one it finds if multiple are selected. This method only
// supports strings, numbers and booleans. Returns value as a string or `nil`
// if the value could not be found.
func (r *fieldExportReconciler) getSourcePathFromResource(
	ctx context.Context,
	from acktypes.AWSResource,
	path string,
) (*string, error) {
	obj, err := UnstructuredConverter.ToUnstructured(from.RuntimeObject())
	if err != nil {
		return nil, err
	}

	query, err := jq.Parse(path)
	if err != nil {
		return nil, ackerr.FieldExportInvalidPath
	}

	qctx, cancel := context.WithTimeout(ctx, fieldExportQueryTimeout)
	defer cancel()
	iter := query.RunWithContext(qctx, obj)

	// Currently we only support exporting a single selection
	result, ok := iter.Next()
	if !ok {
		return nil, nil
	}

	// Handle query errors
	if err, ok := result.(error); ok {
		if stderrors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, ackerr.NewTerminalError(fmt.Errorf(
				"path query did not finish within %s", fieldExportQueryTimeout))
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ackerr.FieldExportQueryFailed
	}

	var stringResult string
	switch v := result.(type) {
	case nil:
		return nil, nil
	case string:
		stringResult = v
	case bool:
		stringResult = strconv.FormatBool(v)
	case int:
		stringResult = strconv.Itoa(v)
	case float64:
		stringResult = strconv.FormatFloat(v, 'f', -1, 64)
	case *big.Int:
		stringResult = v.String()
	default:
		return nil, ackerr.NewTerminalError(errFieldExportUnsupportedType)
	}
	return &stringResult, nil
}

// writeToConfigMap will patch an existing config map to add an exported field
// value. By default the key will be "<namespace>.<name>" using values from the
// exporter that created it.
func (r *fieldExportReconciler) writeToConfigMap(
	ctx context.Context,
	sourceValue string,
	desired *ackv1alpha1.FieldExport,
	resolvedNamespace string,
) error {
	// Construct the data key
	key := fmt.Sprintf("%s.%s", desired.Namespace, desired.Name)
	if desired.Spec.To != nil && desired.Spec.To.Key != nil && strings.TrimSpace(*desired.Spec.To.Key) != "" {
		key = *desired.Spec.To.Key
	}

	// Get the initial configmap
	nsn := types.NamespacedName{
		Name:      *desired.Spec.To.Name,
		Namespace: resolvedNamespace,
	}

	cm := &corev1.ConfigMap{}
	err := r.apiReader.Get(ctx, nsn, cm)
	if err != nil {
		return errors.Wrap(err, ackerr.FieldExportMissingConfigMap.Error())
	}

	// Update the field
	patch := client.StrategicMergeFrom(cm.DeepCopy())
	if cm.Data == nil {
		cm.Data = make(map[string]string, 1)
	}
	cm.Data[key] = sourceValue

	ackrtlog.DebugFieldExport(r.log, desired, "patching target config map")
	err = patchMetadataAndSpec(ctx, r.kc, cm, patch)
	if err != nil {
		return err
	}
	ackrtlog.InfoFieldExport(r.log, desired, "patched target config map")

	return nil
}

// writeToSecret will patch an existing secret to add an exported field value.
// By default the key will be "<namespace>.<name>" using values from the
// exporter that created it.
func (r *fieldExportReconciler) writeToSecret(
	ctx context.Context,
	sourceValue string,
	desired *ackv1alpha1.FieldExport,
	resolvedNamespace string,
) error {
	// Construct the data key
	key := fmt.Sprintf("%s.%s", desired.Namespace, desired.Name)
	if desired.Spec.To != nil && desired.Spec.To.Key != nil && strings.TrimSpace(*desired.Spec.To.Key) != "" {
		key = *desired.Spec.To.Key
	}

	// Get the initial secret
	nsn := types.NamespacedName{
		Name:      *desired.Spec.To.Name,
		Namespace: resolvedNamespace,
	}

	secret := &corev1.Secret{}
	err := r.apiReader.Get(ctx, nsn, secret)
	if err != nil {
		return errors.Wrap(err, ackerr.FieldExportMissingSecret.Error())
	}

	// Update the field
	patch := client.StrategicMergeFrom(secret.DeepCopy())
	if secret.Data == nil {
		secret.Data = make(map[string][]byte, 1)
	}
	secret.Data[key] = []byte(sourceValue)

	ackrtlog.DebugFieldExport(r.log, desired, "patching target secret")
	err = patchMetadataAndSpec(ctx, r.kc, secret, patch)
	if err != nil {
		return err
	}
	ackrtlog.InfoFieldExport(r.log, desired, "patched target secret")

	return nil
}

// onError will patch the FieldExport with the given error and return the
// same error back
func (r *fieldExportReconciler) onError(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
	err error,
) error {
	if isTerminalError(err) {
		r.patchTerminalCondition(ctx, res, err)
	} else {
		r.patchRecoverableCondition(ctx, res, err)
	}
	setFieldExportReady(res, corev1.ConditionFalse, fieldExportReasonExportFailed, err.Error())
	return err
}

// onSuccess will patch the FieldExport with a ready condition and
// return any errors that occurred while patching
func (r *fieldExportReconciler) onSuccess(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
) error {
	setFieldExportReady(res, corev1.ConditionTrue, "", "")
	return nil
}

// resetConditions removes all conditions from the field export CR.
func (r *fieldExportReconciler) resetConditions(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.resetConditions")
	defer exit(err)

	res.Status.Conditions = []*ackv1alpha1.Condition{}
	return err
}

// patchRecoverableCondition updates the recoverable condition status of the
// field export CR. The resource passed in the parameter gets updated with the
// conditions
func (r *fieldExportReconciler) patchRecoverableCondition(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
	err error,
) error {
	// Recoverable condition
	var recoverableCondition *ackv1alpha1.Condition = nil
	for _, condition := range res.Status.Conditions {
		if condition.Type == ackv1alpha1.ConditionTypeRecoverable {
			recoverableCondition = condition
			break
		}
	}

	if recoverableCondition == nil {
		recoverableCondition = &ackv1alpha1.Condition{
			Type: ackv1alpha1.ConditionTypeRecoverable,
		}
		res.Status.Conditions = append(res.Status.Conditions, recoverableCondition)
	}

	var errMessage string
	if err != nil {
		errMessage = err.Error()
		recoverableCondition.Status = corev1.ConditionTrue
		recoverableCondition.Message = &errMessage
	}

	return nil
}

// patchTerminalCondition updates the terminal condition status of the
// field export CR. The resource passed in the parameter gets updated with the
// conditions
func (r *fieldExportReconciler) patchTerminalCondition(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
	err error,
) error {
	// Terminal condition
	var terminalCondition *ackv1alpha1.Condition = nil
	for _, condition := range res.Status.Conditions {
		if condition.Type == ackv1alpha1.ConditionTypeTerminal {
			terminalCondition = condition
			break
		}
	}

	if terminalCondition == nil {
		terminalCondition = &ackv1alpha1.Condition{
			Type: ackv1alpha1.ConditionTypeTerminal,
		}
		res.Status.Conditions = append(res.Status.Conditions, terminalCondition)
	}

	var errMessage string
	if err != nil {
		errMessage = err.Error()
		terminalCondition.Status = corev1.ConditionTrue
		terminalCondition.Message = &errMessage
	}

	return nil
}

// patchResourceStatus patches the Status for FieldExport into k8s. The field export
// 'res' also gets updated with the content returned from apiserver.
// TODO(vijtrip2): Refactor this and use single 'patchResourceStatus' method
// for all reconcilers
func (r *fieldExportReconciler) patchResourceStatus(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
	base *ackv1alpha1.FieldExport,
) error {
	rlog := ackrtlog.FromContext(ctx)
	return patchStatus(ctx, r.kc, r.apiReader, res, client.MergeFrom(base), rlog)
}

// markManaged places the supplied resource under the management of ACK.
// It adds the finalizer string, patches the object in etcd and updates
// the object 'res' in parameter with latest metadata.
func (r *fieldExportReconciler) markManaged(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
) error {
	if !k8sctrlutil.ContainsFinalizer(res, fieldExportFinalizerString) {
		base := res.DeepCopy()
		k8sctrlutil.AddFinalizer(res, fieldExportFinalizerString)
		return r.patchResourceMetadataAndSpec(ctx, res, base)
	}
	return nil
}

// markUnmanaged removes the supplied resource from management by ACK.
// It removes the finalizer string, patches the object in etcd and updates
// the object 'res' in parameter with latest metadata.
func (r *fieldExportReconciler) markUnmanaged(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
) error {
	if k8sctrlutil.ContainsFinalizer(res, fieldExportFinalizerString) {
		base := res.DeepCopy()
		k8sctrlutil.RemoveFinalizer(res, fieldExportFinalizerString)
		return r.patchResourceMetadataAndSpec(ctx, res, base)
	}
	return nil
}

// patchResourceMetadataAndSpec patches the Metadata and Spec for FieldExport into
// k8s. The field export 'res' also gets updated with content returned from
// apiserver.
// TODO(vijtrip2@): Refactor this and use single 'patchResourceMetadataAndSpec' method
// for all reconcilers
func (r *fieldExportReconciler) patchResourceMetadataAndSpec(
	ctx context.Context,
	res *ackv1alpha1.FieldExport,
	base *ackv1alpha1.FieldExport,
) error {
	// k8s Client Patch call updates the status of original object with the
	// content returned from apiserver.
	// Keep a copy of status field to reset the status of 'res' after patch call
	resStatusCopy := res.DeepCopy().Status

	err := patchMetadataAndSpec(ctx, r.kc, res, client.MergeFrom(base))
	res.Status = resStatusCopy
	return err
}

// handleReconcileError will handle errors from reconcile handlers, which
// respects runtime errors.
func (r *fieldExportReconciler) handleReconcileError(err error) (ctrlrt.Result, error) {
	if err == nil || err == ackerr.Terminal {
		return ctrlrt.Result{}, nil
	}

	var requeueNeededAfter *requeue.RequeueNeededAfter
	if errors.As(err, &requeueNeededAfter) {
		after := requeueNeededAfter.Duration()
		r.log.V(1).Info(
			"requeue needed after error",
			"error", requeueNeededAfter.Unwrap(),
			"after", after,
		)
		return ctrlrt.Result{RequeueAfter: after}, nil
	}

	var requeueNeeded *requeue.RequeueNeeded
	if errors.As(err, &requeueNeeded) {
		r.log.V(1).Info(
			"requeue needed error",
			"error", requeueNeeded.Unwrap(),
		)
		return ctrlrt.Result{Requeue: true}, nil
	}

	var noRequeue *requeue.NoRequeue
	if errors.As(err, &noRequeue) {
		r.log.V(1).Info(
			"error did not need requeue",
			"error", noRequeue.Error(),
		)
		return ctrlrt.Result{}, nil
	}

	if isTerminalError(err) {
		return ctrlrt.Result{}, nil
	}

	return ctrlrt.Result{}, err
}

// fieldExportResourceReconciler is responsible for reconciling the state of any
// changes to an ACK resource, whose changes may need to be reflected in a field
// export. It implements the upstream controller-runtime `Reconciler` interface.
type fieldExportResourceReconciler struct {
	fieldExportReconciler
	rd acktypes.AWSResourceDescriptor
}

// NewFieldExportReconcilerForAWSResource returns a new FieldExportReconciler object
func NewFieldExportReconcilerForAWSResource(
	sc acktypes.ServiceController,
	log logr.Logger,
	cfg ackcfg.Config,
	metrics *ackmetrics.Metrics,
	cache ackrtcache.Caches,
	rd acktypes.AWSResourceDescriptor,
) acktypes.FieldExportReconciler {
	return NewFieldExportResourceReconcilerWithClient(sc, log, cfg, metrics, cache, nil, nil, rd)
}

// NewFieldExportResourceReconcilerWithClient returns a new
// FieldExportReconciler object with specified k8s client and Reader. Currently
// this function is used for testing purpose only because
// "FieldExportReconciler" struct is not available outside 'runtime' package for
// dependency injection.
func NewFieldExportResourceReconcilerWithClient(
	sc acktypes.ServiceController,
	log logr.Logger,
	cfg ackcfg.Config,
	metrics *ackmetrics.Metrics,
	cache ackrtcache.Caches,
	kc client.Client,
	apiReader client.Reader,
	rd acktypes.AWSResourceDescriptor,
) acktypes.FieldExportReconciler {
	return &fieldExportResourceReconciler{
		fieldExportReconciler: fieldExportReconciler{
			reconciler: reconciler{
				sc:        sc,
				log:       log.WithName("field-export-reconciler"),
				cfg:       cfg,
				metrics:   metrics,
				carmCache: cache,
				kc:        kc,
				apiReader: apiReader,
			},
		},
		rd: rd,
	}
}

// BindControllerManager sets up the FieldExportReconciler with an instance of
// an upstream controller-runtime.Manager, watching for changes in AWS Resource
// CRs
func (r *fieldExportResourceReconciler) BindControllerManager(mgr ctrlrt.Manager) error {
	r.kc = mgr.GetClient()
	r.apiReader = mgr.GetAPIReader()

	if ackcompare.IsNil(r.rd) {
		return errors.New("cannot bind to AWS resource. reconciler marked for reconciling field exports")
	}

	return ctrlrt.NewControllerManagedBy(
		mgr,
	).For(
		r.rd.EmptyRuntimeObject(),
	).WithEventFilter(
		// Update on both status and spec changes
		predicate.ResourceVersionChangedPredicate{},
	).Named(
		"field-export." + r.rd.GroupVersionKind().String(),
	).Complete(r)
}

// Reconcile implements `controller-runtime.Reconciler` and handles reconciling
// an ACK Resource CRUD request
func (r *fieldExportResourceReconciler) Reconcile(ctx context.Context, req ctrlrt.Request) (ctrlrt.Result, error) {
	return r.handleReconcileError(r.reconcileSourceResource(ctx, req))
}

// reconcileSourceResource handles updates to any other (not `FieldExport`) ACK
// resources
func (r *fieldExportResourceReconciler) reconcileSourceResource(ctx context.Context, req ctrlrt.Request) error {
	res, err := r.getSourceResource(ctx, r.rd, req.NamespacedName)
	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			// Can't attach this error to any particular FieldExport object, so
			// it will only be displayed in the controller logs.
			return requeue.None(err)
		}
		return nil
	}

	// Get each of the exports referencing this AWS resource
	exports, err := r.GetFieldExportsForResource(ctx,
		r.rd.GroupVersionKind().GroupKind(),
		types.NamespacedName{
			Namespace: res.MetaObject().GetNamespace(),
			Name:      res.MetaObject().GetName(),
		},
	)
	if err != nil {
		return err
	}

	// Sync every export so one failing export does not block its siblings;
	// terminal errors are already recorded on the export's own conditions.
	var errs []error
	for _, export := range exports {
		if export.DeletionTimestamp != nil {
			continue
		}
		if _, err := r.Sync(ctx, res, export); err != nil && !isTerminalError(err) {
			errs = append(errs, err)
		}
	}

	return stderrors.Join(errs...)
}

// setFieldExportReady sets the field export's Ready condition.
func setFieldExportReady(
	res *ackv1alpha1.FieldExport,
	status corev1.ConditionStatus,
	reason string,
	message string,
) {
	var ready *ackv1alpha1.Condition
	for _, condition := range res.Status.Conditions {
		if condition.Type == ackv1alpha1.ConditionTypeReady {
			ready = condition
			break
		}
	}
	if ready == nil {
		ready = &ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeReady}
		res.Status.Conditions = append(res.Status.Conditions, ready)
	}
	ready.Status = status
	ready.Reason, ready.Message = nil, nil
	if reason != "" {
		ready.Reason = &reason
	}
	if message != "" {
		ready.Message = &message
	}
}

// isTerminalError returns true if err is a TerminalError, held by value like
// the FieldExport errors in pkg/errors, or by pointer like the ones
// ackerr.NewTerminalError returns.
func isTerminalError(err error) bool {
	var value ackerr.TerminalError
	var pointer *ackerr.TerminalError
	return errors.As(err, &value) || errors.As(err, &pointer)
}
