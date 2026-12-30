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
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	backoff "github.com/cenkalti/backoff/v4"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlrtcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	"github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	"github.com/aws-controllers-k8s/runtime/pkg/runtime/iamroleselector"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

const (
	backoffReadOneTimeout = 10 * time.Second
	// The default duration to trigger the sync for an ACK resource after
	// the successful reconciliation. This behavior for a resource can be
	// overriden by RequeueOnSuccessSeconds configuration for that resource.
	defaultResyncPeriod = 10 * time.Hour
	// roleARNNotAvailableRequeueDelay is the default duration to requeue the
	// resource if the CARM or IAMRoleSelector cache is not synced yet, or if
	// the roleARN is not available.
	roleARNNotAvailableRequeueDelay = 15 * time.Second
	// shutdownGracePeriod is how long an in-flight reconciliation keeps running
	// after the controller starts shutting down. It stays well below the
	// controller Pod's terminationGracePeriodSeconds (10s in the Helm chart),
	// so the reconciliation can still patch the resource's status before the
	// Pod is killed, and below the leader election lease duration (15s).
	shutdownGracePeriod = 5 * time.Second
)

// statusAfterCreateBackoff spaces the attempts of patchStatusAfterCreate, and
// statusAfterCreateTimeout limits the whole of it: the attempts, the one in
// flight included, the waits between them and the read of the CR after a
// failure. Its clock starts when the patch starts, not when the controller
// starts shutting down, since the patch is not canceled with the reconcile's
// context.
var (
	statusAfterCreateBackoff = wait.Backoff{
		Steps:    5,
		Duration: 200 * time.Millisecond,
		Factor:   2,
		Jitter:   0.1,
	}
	statusAfterCreateTimeout = shutdownGracePeriod
)

// reconciler describes a generic reconciler within ACK.
type reconciler struct {
	sc        acktypes.ServiceController
	kc        client.Client
	apiReader client.Reader
	log       logr.Logger
	cfg       ackcfg.Config
	carmCache ackrtcache.Caches
	irsCache  *iamroleselector.Cache
	metrics   *ackmetrics.Metrics
	// deletionPolicyNamespaces is the running namespace cache used to read
	// the namespace deletion-policy annotation, or nil if none can run. It
	// is separate from carmCache because the CARM namespace annotations
	// (owner account, region, endpoint URL) must stay gated on CARM.
	deletionPolicyNamespaces *ackrtcache.NamespaceCache
}

// resourceReconciler is responsible for reconciling the state of a SINGLE KIND of
// Kubernetes custom resources (CRs) that represent AWS service API resources.
// It implements the upstream controller-runtime `Reconciler` interface.
//
// The upstream controller-runtime.Manager object ends up managing MULTIPLE
// controller-runtime.Controller objects (each containing a single resourceReconciler
// object)s and sharing watch and informer queues across those controllers.
type resourceReconciler struct {
	reconciler
	rmf          acktypes.AWSResourceManagerFactory
	rd           acktypes.AWSResourceDescriptor
	resyncPeriod time.Duration
}

// GroupVersionKind returns the string containing the API group, version and
// kind reconciled by this reconciler
func (r *resourceReconciler) GroupVersionKind() *schema.GroupVersionKind {
	if r.rd == nil {
		return nil
	}
	gvk := r.rd.GroupVersionKind()
	return &gvk
}

// BindControllerManager sets up the AWSResourceReconciler with an instance
// of an upstream controller-runtime.Manager
func (r *resourceReconciler) BindControllerManager(mgr ctrlrt.Manager) error {
	if r.rmf == nil {
		return ackerr.NilResourceManagerFactory
	}
	r.kc = mgr.GetClient()
	r.apiReader = mgr.GetAPIReader()
	rd := r.rmf.ResourceDescriptor()
	maxConcurrentReconciles := r.cfg.GetReconcileResourceMaxConcurrency(rd.GroupVersionKind().Kind)

	return ctrlrt.NewControllerManagedBy(
		mgr,
	).For(
		rd.EmptyRuntimeObject(),
	).WithEventFilter(
		eventFilterFor(r.cfg),
	).WithOptions(
		ctrlrtcontroller.Options{
			MaxConcurrentReconciles: maxConcurrentReconciles,
		},
	).Complete(r)
}

// eventFilterFor returns the predicate that decides which events for a
// resource trigger a reconcile.
//
// By default only spec/generation changes trigger a reconcile. The
// ignore-field-drift feature is configured via an annotation, and changing
// (or removing) that annotation must trigger a reconcile so the new set of
// ignored fields takes effect promptly rather than waiting for the next
// resync or spec edit. A malformed annotation is not requeued at all, so an
// annotation change is the only way out of its ACK.Terminal condition. We
// therefore add AnnotationChangedPredicate ONLY when the feature gate is
// enabled, so controllers that do not use the feature keep the prior
// (spec/generation-only) trigger behavior.
func eventFilterFor(cfg ackcfg.Config) predicate.Predicate {
	if cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) {
		return predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.AnnotationChangedPredicate{},
		)
	}
	return predicate.GenerationChangedPredicate{}
}

// SecretValueFromReference fetches the value of a Secret given a
// SecretKeyReference.
func (r *reconciler) SecretValueFromReference(
	ctx context.Context,
	ref *ackv1alpha1.SecretKeyReference,
) (string, error) {

	if ref == nil {
		return "", nil
	}

	// During the reconcile process, the resourceNamespace is stored in the context
	// and can be used to fetch the secret if the namespace is not provided in the
	// SecretKeyReference.
	//
	// NOTE(a-hilaly): When refactoring the runtime, we might want to consider passing
	// the ObjectMeta in the context.
	ownerNamespace := ""
	ctxResourceNamespace := ctx.Value("resourceNamespace")
	if ctxResourceNamespace != nil {
		if ctxNamespace, ok := ctxResourceNamespace.(string); ok {
			ownerNamespace = ctxNamespace
		}
	}

	// Validate cross-namespace access. Performing this here (rather than in
	// generated code) ensures every caller is covered, including custom
	// update functions and hooks that call SecretValueFromReference directly.
	//
	// When the flag is disabled and the secret targets a different namespace,
	// a terminal error is returned; the caller's condition-handling machinery
	// sets the ACK.Terminal condition from the error message.
	namespace, _, err := ValidateCrossNamespaceReferenceString(
		r.cfg.EnableCrossNamespace,
		ownerNamespace,
		ref.Namespace,
		ref.Name,
	)
	if err != nil {
		return "", ackerr.NewTerminalError(err)
	}
	nsn := client.ObjectKey{
		Namespace: namespace,
		Name:      ref.Name,
	}
	var secret corev1.Secret
	if err := r.apiReader.Get(ctx, nsn, &secret); err != nil {
		return "", ackerr.SecretNotFound
	}

	// Currently we have only Opaque secrets in scope.
	if secret.Type != corev1.SecretTypeOpaque {
		return "", ackerr.SecretTypeNotSupported
	}

	if value, ok := secret.Data[ref.Key]; ok {
		valuestr := string(value)
		return valuestr, nil
	}

	return "", ackerr.SecretNotFound
}

// WriteToSecret writes a value to a Secret given the namespace, name,
// and key of the Secret. An empty namespace means the resource's namespace.
func (r *reconciler) WriteToSecret(
	ctx context.Context,
	sourceValue string,
	namespace string,
	name string,
	key string,
) error {

	ownerNamespace := ""
	ctxResourceNamespace := ctx.Value("resourceNamespace")
	if ctxResourceNamespace != nil {
		if ctxNamespace, ok := ctxResourceNamespace.(string); ok {
			ownerNamespace = ctxNamespace
		}
	}

	// Apply the same cross-namespace policy as SecretValueFromReference, so
	// every caller that exports a value is covered.
	namespace, _, err := ValidateCrossNamespaceReferenceString(
		r.cfg.EnableCrossNamespace,
		ownerNamespace,
		namespace,
		name,
	)
	if err != nil {
		return ackerr.NewTerminalError(err)
	}

	// Get the initial secret
	nsn := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}

	secret := &corev1.Secret{}
	err = r.apiReader.Get(ctx, nsn, secret)
	if err != nil {
		return ackerr.SecretNotFound
	}

	// Update the field
	patch := client.StrategicMergeFrom(secret.DeepCopy())
	if secret.Data == nil {
		secret.Data = make(map[string][]byte, 1)
	}
	secret.Data[key] = []byte(sourceValue)

	err = r.kc.Patch(ctx, secret, patch)
	if err != nil {
		return err
	}

	return nil
}

// Reconcile implements `controller-runtime.Reconciler` and handles reconciling
// a CR CRUD request
func (r *resourceReconciler) Reconcile(ctx context.Context, req ctrlrt.Request) (ctrlrt.Result, error) {
	// Let a reconciliation that is in flight when the controller shuts down
	// finish, instead of failing its AWS calls with "context canceled" and
	// marking the resource ACK.ResourceSynced=Unknown.
	ctx, cancel := withShutdownGrace(ctx, shutdownGracePeriod)
	defer cancel()

	desired, err := r.getAWSResource(ctx, req)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// resource wasn't found. just ignore these.
			return ctrlrt.Result{}, nil
		}
		return ctrlrt.Result{}, err
	}
	latest := desired.DeepCopy()

	rlog := ackrtlog.NewResourceLogger(
		r.log, desired,
		// All the fields for a resource that do not change during reconciliation
		// can be initialized during resourceLogger creation
		"kind", r.rd.GroupVersionKind().Kind,
		"namespace", req.Namespace,
		"name", req.Name,
	)
	// We're storing a logger pointer in the context, so that any changes to the logger
	// will be reflected in the context.
	ctx = context.WithValue(ctx, ackrtlog.ContextKey, rlog)
	ctx = context.WithValue(ctx, "resourceNamespace", req.Namespace)

	// If a user has specified a namespace that is annotated with the
	// an owner account ID, we need an appropriate role ARN to assume
	// in order to perform the reconciliation. The roles ARN are typically
	// stored in the `ack-role-account-map` ConfigMap in the ACK system namespace.
	// If the ConfigMap is not created, or not populated with an
	// accountID to roleARN mapping, we need to properly requeue with a
	// helpful message to the user.
	acctID, needCARMLookup := r.getOwnerAccountID(desired)

	var roleARN ackv1alpha1.AWSResourceName
	if teamID := r.getTeamID(desired); teamID != "" && r.cfg.FeatureGates.IsEnabled(featuregate.TeamLevelCARM) {
		// The user is specifying a namespace that is annotated with a team ID.
		// Requeue if the corresponding roleARN is not available in the Teams configmap.
		// Additionally, set the account ID to the role's account ID.
		roleARN, err = r.getRoleARN(string(teamID), ackrtcache.ACKRoleTeamMap)
		if err != nil {
			return r.handleCacheError(ctx, err, desired)
		}
		parsedARN, err := arn.Parse(string(roleARN))
		if err != nil {
			return ctrlrt.Result{}, fmt.Errorf("parsing role ARN %q from %q configmap: %v", roleARN, ackrtcache.ACKRoleTeamMap, err)
		}
		acctID = ackv1alpha1.AWSAccountID(parsedARN.AccountID)
	} else if needCARMLookup && r.cfg.EnableCARM {
		// The user is specifying a namespace that is annotated with an owner account ID.
		// Requeue if the corresponding roleARN is not available in the Accounts configmap.
		roleARN, err = r.getRoleARN(string(acctID), ackrtcache.ACKRoleAccountMap)
		if err != nil {
			return r.handleCacheError(ctx, err, desired)
		}
		parsedARN, err := arn.Parse(string(roleARN))
		if err != nil {
			return ctrlrt.Result{}, fmt.Errorf("parsing role ARN %q from %q configmap: %v", roleARN, ackrtcache.ACKRoleTeamMap, err)
		}
		acctID = ackv1alpha1.AWSAccountID(parsedARN.AccountID)
	}

	var selector *ackv1alpha1.IAMRoleSelector

	if r.cfg.FeatureGates.IsEnabled(featuregate.IAMRoleSelector) {
		// Until the cache has synced, Matches finds no selector, and the
		// resource would be reconciled with the controller's own role. Nothing
		// was observed yet, so requeue without touching the conditions.
		if !r.irsCache.HasSynced() {
			rlog.Info("IAMRoleSelector cache has not synced yet, requeueing")
			return ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, nil
		}
		// If the IAMRoleSelector feature gate is enabled, we need to check if there
		// are any matching IAMRoleSelectors for this resource. If there are, we
		// override the roleARN from CARM (if any) with the one from the selector.
		selectors, err := r.irsCache.Matches(
			desired.RuntimeObject(),
		)
		if err != nil {
			return ctrlrt.Result{}, fmt.Errorf("checking for matching IAMRoleSelectors: %w", err)
		}
		if len(selectors) > 1 {
			// We do not support multiple matching selectors for now.
			return ctrlrt.Result{}, fmt.Errorf("multiple (%d) matching IAMRoleSelectors found", len(selectors))
		}
		if len(selectors) == 1 {
			rlog.WithValues("iam_role_selector", selectors[0].Name)
			roleARN = ackv1alpha1.AWSResourceName(selectors[0].Spec.ARN)
			selector = selectors[0]
			rlog.Info("using role ARN from IAMRoleSelector")
			parsedARN, err := arn.Parse(string(roleARN))
			if err != nil {
				return ctrlrt.Result{}, fmt.Errorf("parsing role ARN %q from IAMRoleSelector %q: %v", roleARN, selectors[0].Name, err)
			}
			acctID = ackv1alpha1.AWSAccountID(parsedARN.AccountID)
		}
		// If no role selectors matched, reset to the controller's account ID so that the cross-account
		// check below appropriately fails.
		if len(selectors) == 0 && roleARN == "" {
			acctID = ackv1alpha1.AWSAccountID(r.cfg.AccountID)
		}
	}

	region := r.getRegion(desired)
	endpointURL, err := r.getEndpointURL(desired)
	if err != nil {
		return r.failBeforeSync(ctx, desired, selector, err)
	}
	gvk := r.rd.GroupVersionKind()

	// If the user has specified a region that is different from the
	// region the resource currently exists in, we need to stop the
	// reconciliation and report the drift on the resource.
	if desiredRegion, drifted := r.regionDrifted(desired); drifted {
		msg := fmt.Sprintf(
			"Resource already exists in region %s, but the desired state specifies region %s. ",
			region, desiredRegion,
		)
		rlog.Info(
			msg,
			"current_region", region,
			"desired_region", desiredRegion,
		)
		return r.failBeforeSync(ctx, desired, selector, errors.New(msg))
	}

	// Similarly, if the user has specified an account ID that is different
	// from the account ID the resource currently exists in, we need to
	// stop the reconciliation and report the drift on the resource.
	if desired.Identifiers() != nil && desired.Identifiers().OwnerAccountID() != nil && *desired.Identifiers().OwnerAccountID() != acctID {
		msg := fmt.Sprintf(
			"Resource already exists in account %s, but the role used for reconciliation is in account %s. ",
			*desired.Identifiers().OwnerAccountID(), acctID,
		)
		rlog.Info(
			msg,
			"current_account", *desired.Identifiers().OwnerAccountID(),
			"desired_account", acctID,
		)
		return r.failBeforeSync(ctx, desired, selector, errors.New(msg))
	}

	// The config pivot to the roleARN will happen if it is not empty.
	// in the NewResourceManager
	clientConfig, err := r.sc.NewAWSConfig(ctx, region, &endpointURL, roleARN, gvk, desired.MetaObject().GetLabels())
	if err != nil {
		return ctrlrt.Result{}, err
	}

	rlog.WithValues(
		"account", acctID,
		"role", roleARN,
		"region", region,
	)

	rm, err := r.rmf.ManagerFor(
		r.cfg, clientConfig, r.log, r.metrics, r, acctID, region, roleARN,
	)
	if err != nil {
		return ctrlrt.Result{}, err
	}
	latest, err = r.reconcile(ctx, rm, desired)
	if latest != nil {
		setIAMRoleSelectorCondition(latest, selector)
	}
	return r.HandleReconcileError(ctx, desired, latest, err)
}

// failBeforeSync stops the reconciliation on err, a drift found before the
// resource is synced, and patches the resource's conditions to report it the
// way Sync reports an error it can recover from: ACK.Recoverable is True with
// the error, ACK.ResourceSynced is Unknown and Ready is False.
//
// err is returned, so the resource is requeued with a backoff and goes back
// to synced on its own once the drift is fixed. A drift is usually fixed
// outside of the spec, in the region annotation, the namespace's default
// region, CARM or an IAMRoleSelector, and none of these changes the
// resource's generation.
func (r *resourceReconciler) failBeforeSync(
	ctx context.Context,
	desired acktypes.AWSResource,
	selector *ackv1alpha1.IAMRoleSelector,
	err error,
) (ctrlrt.Result, error) {
	r.resetConditions(ctx, desired)
	latest := desired.DeepCopy()
	reason := err.Error()
	ackcondition.SetRecoverable(latest, corev1.ConditionTrue, &reason, nil)
	// There is no resource manager yet, and ensureConditions does not need
	// one when the reconciliation failed.
	r.ensureConditions(ctx, nil, latest, err)
	setIAMRoleSelectorCondition(latest, selector)
	return r.HandleReconcileError(ctx, desired, latest, err)
}

func setIAMRoleSelectorCondition(r acktypes.AWSResource, selector *ackv1alpha1.IAMRoleSelector) {
	if selector == nil {
		return
	}

	message := fmt.Sprintf(condition.IAMRoleSelectedMessage, selector.Spec.ARN, selector.GetName(), selector.GetResourceVersion())
	condition.SetIAMRoleSelected(r, corev1.ConditionTrue, &condition.IAMRoleSelectedReason, &message)
}

// regionDrifted returns the target region of the desired resource, and true
// if it is different from the region the resource exists in. Target region
// can be derived from the following places, in this order:
// 1) the region annotation on the resource
// 2) from the namespace annotation
// 3) the controller's region
func (r *resourceReconciler) regionDrifted(desired acktypes.AWSResource) (ackv1alpha1.AWSRegion, bool) {
	if desired.Identifiers() == nil || desired.Identifiers().Region() == nil {
		return "", false
	}

	currentRegion := desired.Identifiers().Region()

	// look for region in CR metadata annotations
	resAnnotations := desired.MetaObject().GetAnnotations()
	region, ok := resAnnotations[ackv1alpha1.AnnotationRegion]
	if ok {
		return ackv1alpha1.AWSRegion(region), ackv1alpha1.AWSRegion(region) != *currentRegion
	}

	// look for default region in namespace metadata annotations
	ns := desired.MetaObject().GetNamespace()
	nsRegion, ok := r.carmCache.Namespaces.GetDefaultRegion(ns)
	if !ok {
		nsRegion, ok = r.irsCache.Namespaces.GetDefaultRegion(ns)
	}
	if ok {
		return ackv1alpha1.AWSRegion(nsRegion), ackv1alpha1.AWSRegion(nsRegion) != *currentRegion
	}

	// use controller configuration region
	return ackv1alpha1.AWSRegion(r.cfg.Region), ackv1alpha1.AWSRegion(r.cfg.Region) != *currentRegion
}

func (r *resourceReconciler) handleCacheError(
	ctx context.Context,
	err error,
	desired acktypes.AWSResource,
) (ctrlrt.Result, error) {
	// TODO(a-hilaly): Refactor all the reconcile function to make it
	// easier to understand and maintain.
	reason := err.Error()
	latest := desired.DeepCopy()
	// set ResourceSynced condition to false with proper error message
	condition.SetSynced(latest, corev1.ConditionFalse, &condition.UnavailableIAMRoleMessage, &reason)
	return r.HandleReconcileError(ctx, desired, latest, requeue.NeededAfter(err, roleARNNotAvailableRequeueDelay))
}

// Handles the population of ACK Resource fields from annotation.
func (r *resourceReconciler) handlePopulation(
	ctx context.Context,
	desired acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.handlePopulation")
	defer func() {
		exit(err)
	}()
	// If the resource is being adopted by force, we need to access
	// the required field passed by annotation and attempt a read.
	rlog.Debug("Populating Resource")
	adoptionPolicy, err := GetAdoptionPolicy(desired)
	if err != nil {
		return nil, err
	}
	adoptionFields, err := ExtractAdoptionFields(desired)
	if err != nil {
		// if the user does not provide adoption fields and the policy
		// is adopt-or-create, we will assume the adoption fields are passed
		// in Spec
		if adoptionPolicy == AdoptionPolicy_AdoptOrCreate {
			return desired, nil
		}
		return desired, ackerr.NewTerminalError(err)
	}

	populated := desired.DeepCopy()
	err = populated.PopulateResourceFromAnnotation(adoptionFields)
	// maybe don't return errors when it's adopt-or-create?
	//
	// TODO (michaelhtm) change PopulateResourceFromAnnotation to understand
	// adopt-or-create, and validate Spec fields are not nil...
	if err != nil && adoptionPolicy != AdoptionPolicy_AdoptOrCreate {
		return nil, fmt.Errorf("Error populating adoption fields: %v", err)
	}

	return populated, nil
}

// reconcile either cleans up a deleted resource or ensures that the supplied
// AWSResource's backing API resource matches the supplied desired state.
//
// It returns a copy of the resource that represents the latest observed state.
func (r *resourceReconciler) reconcile(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	if res.IsBeingDeleted() {
		// Ensure the resource is managed before attempting delete
		if !r.rd.IsManaged(res) {
			return res, nil
		}
		// We only delete resources that are not read-only and have a deletion
		// policy set to delete.
		deletionPolicy, err := r.getDeletionPolicy(ctx, res)
		if err != nil {
			return res, err
		}
		if deletionPolicy == ackv1alpha1.DeletionPolicyDelete &&
			// If the ReadOnly feature gate is enabled, and the resource is read-only,
			// we don't delete the resource.
			!(r.cfg.FeatureGates.IsEnabled(featuregate.ReadOnlyResources) && IsReadOnly(res)) {
			// Resolve references before deleting the resource.
			// Ignore any errors while resolving the references
			resolved, _, _ := rm.ResolveReferences(ctx, r.apiReader, res)
			return r.deleteResource(ctx, rm, resolved)
		}

		rlog := ackrtlog.FromContext(ctx)
		rlog.Info("AWS resource will not be deleted - deletion policy set to retain")
		if err := r.setResourceUnmanaged(ctx, rm, res); err != nil {
			return res, err
		}
		return r.handleRequeues(ctx, res)
	}
	latest, err := r.Sync(ctx, rm, res)
	if err != nil {
		return latest, err
	}
	return r.handleRequeues(ctx, latest)
}

// Sync ensures that the supplied AWSResource's backing API resource
// matches the supplied desired state.
//
// It returns a copy of the resource that represents the latest observed state.
func (r *resourceReconciler) Sync(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.Sync")
	defer func() {
		exit(err)
	}()

	var latest acktypes.AWSResource // the newly created or mutated resource

	r.resetConditions(ctx, desired)
	defer func() {
		r.ensureConditions(ctx, rm, latest, err)
	}()

	isAdopted := IsAdopted(desired)
	rlog.WithValues("is_adopted", isAdopted)

	// If AdoptionAnnotation feature gate is enabled, and the resource has an adoption
	// annotation and doesn't hold an ACK finalizer, trigger the adoption path.
	needAdoption := NeedAdoption(desired) && !r.rd.IsManaged(desired) && r.cfg.FeatureGates.IsEnabled(featuregate.ResourceAdoption)
	adoptionPolicy, err := GetAdoptionPolicy(desired)
	if err != nil {
		return ackcondition.WithTerminalCondition(desired, err), ackerr.Terminal
	}
	if !needAdoption {
		adoptionPolicy = ""
	}

	// find out if this is read only
	isReadOnly := IsReadOnly(desired) && r.cfg.FeatureGates.IsEnabled(featuregate.ReadOnlyResources)
	if isReadOnly {
		rlog.WithValues("is_read_only", isReadOnly)
	}

	// Fail fast on a syntactically malformed ignore-field-drift annotation
	// before any AWS call or mutation. A malformed path means the user's intent
	// is unclear, and proceeding (create OR update) could reconcile a field the
	// user meant to ignore. The ACK.Terminal condition surfaces the problem on
	// the CR, and the reconcile stops before create/update/read-only handling.
	//
	// It is not requeued: only a change to the annotation can fix it, and with
	// this feature gate enabled an annotation change triggers a reconcile (see
	// eventFilterFor).
	if r.cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) &&
		HasIgnoreFieldDrift(desired) {
		if bad := malformedIgnorePaths(desired); len(bad) > 0 {
			err = fmt.Errorf(
				"ignore-field-drift annotation contains malformed paths %v; "+
					"fix the annotation before reconciliation can proceed", bad,
			)
			return ackcondition.WithTerminalCondition(desired, err), ackerr.Terminal
		}
	}

	rlog.Enter("rm.ResolveReferences")
	resolved, hasReferences, err := rm.ResolveReferences(ctx, r.apiReader, desired)
	rlog.Exit("rm.ResolveReferences", err)
	// TODO (michaelhtm): ignore error only for `adopt` or `read-only`
	if err != nil && (adoptionPolicy == "" || adoptionPolicy == AdoptionPolicy_AdoptOrCreate) && !isReadOnly {
		return ackcondition.WithReferencesResolvedCondition(desired, err), err
	}
	if hasReferences {
		resolved = ackcondition.WithReferencesResolvedCondition(resolved, err)
	}

	if needAdoption {
		populated, err := r.handlePopulation(ctx, desired)
		if err != nil {
			return ackcondition.WithTerminalCondition(desired, err), ackerr.Terminal
		}
		if adoptionPolicy == AdoptionPolicy_AdoptOrCreate {
			// here we assume the spec fields are provided in the spec.
			resolved = resolved.DeepCopy()
			resolved.SetStatus(populated)
		} else {
			resolved = populated
		}
	}

	if !isReadOnly {
		rlog.Enter("rm.EnsureTags")
		err = rm.EnsureTags(ctx, resolved, r.sc.GetMetadata())
		rlog.Exit("rm.EnsureTags", err)
		if err != nil {
			return resolved, err
		}
	}

	rlog.Enter("rm.ReadOne")
	latest, err = rm.ReadOne(ctx, resolved)
	rlog.Exit("rm.ReadOne", err)
	if err != nil {
		if err != ackerr.NotFound {
			return latest, err
		}
		// The controller does not create a resource that the CR adopts or only
		// reads. Without a status patch the CR keeps the conditions an earlier
		// reconcile wrote, and those can say the resource is synced.
		// HandleReconcileError patches status only when Sync returns a resource,
		// so Sync returns a copy of resolved with a Recoverable condition that
		// names the error. The deferred ensureConditions then sets ResourceSynced
		// and Ready from the same error.
		if adoptionPolicy == AdoptionPolicy_Adopt || isAdopted {
			err = ackerr.AdoptedResourceNotFound
			latest = ackcondition.WithRecoverableCondition(resolved, err)
			return latest, err
		}
		if isReadOnly {
			err = ackerr.ReadOnlyResourceNotFound
			latest = ackcondition.WithRecoverableCondition(resolved, err)
			return latest, err
		}
		if latest, err = r.createResource(ctx, rm, resolved, desired); err != nil {
			return latest, err
		}
	} else if adoptionPolicy == AdoptionPolicy_Adopt {
		// References are deliberately NOT restored here. Under this policy the spec
		// is populated from the observed AWS resource, so a declared spec --
		// references included -- is expected to be replaced rather than preserved.
		// Restoring a *Ref would make that one field an exception to the rule.
		rm.FilterSystemTags(latest, r.cfg.ResourceTagKeys)
		if err = r.setResourceManagedAndAdopted(ctx, rm, desired, latest); err != nil {
			return latest, err
		}
		latest, err = r.patchResourceMetadataAndSpec(ctx, rm, desired, latest)
		if err != nil {
			return latest, err
		}
	} else if isReadOnly {
		delta := r.filteredDelta(desired, latest)
		if delta.DifferentAt("Spec") {
			rlog.Info(
				"desired resource state has changed, but resource is read-only - skipping update",
				"skipped", true,
				"diff", delta.Differences,
			)
		}
		return latest, nil
	} else {
		if adoptionPolicy == AdoptionPolicy_AdoptOrCreate {
			// set adopt-or-create resource as managed
			// and requeue to ensure status is patched
			if err = r.setResourceManagedAndAdopted(ctx, rm, desired, latest); err != nil {
				return latest, err
			}
			err = requeue.Needed(fmt.Errorf("adopted resource, requeuing to check for updates"))
			return latest, err
		}
		if latest, err = r.updateResource(ctx, rm, resolved, latest); err != nil {
			return latest, err
		}
	}
	// Attempt to late initialize the resource. If there are no fields to
	// late initialize, this operation will be a no-op.
	//
	// `resolved` is the declared CR (the stored spec, with references
	// resolved). It is threaded in so that, for an ignore-field-drift field
	// that late-init populates from AWS, the late-initialized value can be
	// persisted against the DECLARED (typically unset) base — see
	// lateInitializeResource for details.
	if latest, err = r.lateInitializeResource(ctx, rm, resolved, latest); err != nil {
		return latest, err
	}
	return latest, nil
}

// resetConditions strips the supplied resource of all objects in its
// Status.Conditions collection. We do this at the start of each reconciliation
// loop in order to ensure that the objects in the Status.Conditions collection
// represent the state transitions that occurred in the last reconciliation
// loop. In other words, Status.Conditions should refer to the latest observed
// state read.
func (r *resourceReconciler) resetConditions(
	ctx context.Context,
	res acktypes.AWSResource,
) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.resetConditions")
	defer func() {
		exit(err)
	}()

	ackcondition.Clear(res)
}

// ensureConditions examines the supplied resource's collection of Condition
// objects and ensures that an ACK.ResourceSynced condition is present.
//
// rm is used only when reconcileErr is nil, and may be nil otherwise.
func (r *resourceReconciler) ensureConditions(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
	reconcileErr error,
) {
	if ackcompare.IsNil(res) {
		return
	}

	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.ensureConditions")
	defer func() {
		exit(err)
	}()

	// If the ACK.ResourceSynced condition is not set using the custom hooks,
	// determine the Synced condition using "rm.IsSynced" method
	if ackcondition.Synced(res) == nil {
		condStatus := corev1.ConditionFalse
		synced := false
		condMessage := ackcondition.NotSyncedMessage
		var condReason string
		if reconcileErr == nil {
			rlog.Enter("rm.IsSynced")
			if synced, err = rm.IsSynced(ctx, res); err == nil && synced {
				condStatus = corev1.ConditionTrue
				condMessage = ackcondition.SyncedMessage
			} else if err != nil {
				condReason = err.Error()
			}
			rlog.Exit("rm.IsSynced", err)
		} else {
			condReason = reconcileErr.Error()
			if reconcileErr == ackerr.Terminal {
				// A terminal condition is a stable state for a resource.
				// Terminal conditions indicate that without changes to the
				// desired state of a resource, the resource's desired state
				// will never match the latest observed state. Thus,
				// ACK.ResourceSynced must be False.
				condStatus = corev1.ConditionFalse
				condMessage = ackcondition.NotSyncedMessage
			} else {
				// For any other reconciler error, set synced condition to
				// unknown, since we don't know whether the resource's desired
				// state matches the resource's latest observed state.
				condStatus = corev1.ConditionUnknown
				condMessage = ackcondition.UnknownSyncedMessage
			}
		}
		ackcondition.SetSynced(res, condStatus, &condMessage, &condReason)
	}

	terminal := ackcondition.Terminal(res)
	recoverable := ackcondition.Recoverable(res)
	synced := ackcondition.Synced(res)

	if terminal != nil && terminal.Status == corev1.ConditionTrue {
		ackcondition.SetReady(res, corev1.ConditionFalse, terminal.Message, ptr.To(string(ackv1alpha1.ConditionTypeTerminal)))
	} else if recoverable != nil && recoverable.Status == corev1.ConditionTrue {
		ackcondition.SetReady(res, corev1.ConditionFalse, recoverable.Message, ptr.To(string(ackv1alpha1.ConditionTypeRecoverable)))
	} else if synced != nil {
		ackcondition.SetReady(res, synced.Status, synced.Message, synced.Reason)
	} else {
		ackcondition.SetReady(res, corev1.ConditionUnknown, &ackcondition.UnknownSyncedMessage, nil)
	}
}

// createResource marks the CR as managed by ACK, calls one or more AWS APIs to
// create the backend AWS resource and patches the CR's Metadata, Spec and
// Status back to the Kubernetes API.
//
// When the backend resource modification fails, we return an error along with
// the latest observed state of the CR, and the HandleReconcileError wrapper
// ensures that the CR's Status is patched back to the Kubernetes API. This is
// done in order to ensure things like Conditions are appropriately saved on
// the resource.
//
// The function returns a copy of the CR that has most recently been patched
// back to the Kubernetes API.
//
// stored is the CR with the status the API server holds, the base of the
// status patch at the end of the reconcile (Sync's desired). Once the status
// is patched right after Create, stored's status is moved forward to match;
// see patchStatusAfterCreate.
func (r *resourceReconciler) createResource(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	stored acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.createResource")
	defer func() {
		exit(err)
	}()

	var latest acktypes.AWSResource // the newly created resource

	// Before we create the backend AWS service resources, let's first mark
	// the CR as being managed by ACK. Internally, this means adding a
	// finalizer to the CR; a finalizer that is removed once ACK no longer
	// manages the resource OR if the backend AWS service resource is
	// properly deleted.
	if !r.rd.IsManaged(desired) {
		if err = r.setResourceManaged(ctx, rm, desired); err != nil {
			return nil, err
		}

		// Ensure tags again after adding the finalizer and patching the
		// resource. Patching desired resource omits the controller tags
		// because they are not persisted in etcd. So we again ensure
		// that tags are present before performing the create operation.
		rlog.Enter("rm.EnsureTags")
		err = rm.EnsureTags(ctx, desired, r.sc.GetMetadata())
		rlog.Exit("rm.EnsureTags", err)
		if err != nil {
			return desired, err
		}
	}

	// Hand Create a copy, never `desired` itself, so that `desired` remains a
	// record of what the user declared. Generated sdkCreate only deep-copies the
	// resource it is given partway through: a `custom_implementation` returns
	// before that point and a sdk_create_pre_build_request hook runs before it, so
	// either can mutate the object it receives. This mirrors updateResource, which
	// hands Update `reconcileDesired` for the same reason.
	//
	// Taken after the block above, so the copy carries the finalizer and the
	// controller tags that setResourceManaged and EnsureTags just applied.
	reconcileDesired := desired.DeepCopy()

	rlog.Enter("rm.Create")
	latest, err = rm.Create(ctx, reconcileDesired)
	rlog.Exit("rm.Create", err)

	// `desired`, not `reconcileDesired`; before the error check. See ensureReferences.
	latest = r.ensureReferences(ctx, rm, desired, latest)

	// Set when the resource was created but a later call in the same Create
	// failed. The post-create steps below still run, and this error is
	// returned once they have.
	var postCreateErr error

	if err != nil && ackerr.IsPostCreateError(err) {
		// The resource exists in AWS, so keep the finalizer. Unmanaging here
		// would orphan it: the next reconciliation finds an existing resource
		// with no finalizer and terminally conditions it as not managed by ACK.
		//
		// Finish the post-create steps rather than returning: HandleReconcileError
		// patches only the status, so returning now would drop whatever the
		// Create response set in the spec and metadata, such as AWS-assigned
		// defaults.
		//
		// Must precede the AWS error check below, which a PostCreateError also
		// satisfies.
		postCreateErr = err
		err = nil
	}

	if err != nil {
		// Here we're deciding to set a resource as unmanaged
		// if the error is an AWS API Error. This will ensure
		// that we're only managing (put finalizer) the resources
		// that actually exist in AWS.
		if _, ok := ackerr.AWSError(err); ok {
			mErr := r.setResourceUnmanaged(ctx, rm, desired)
			if mErr != nil {
				return latest, err
			}
		}
		return latest, err
	}

	// The resource now exists in AWS. Record what Create returned, its
	// identifiers above all, before anything else can fail or stop the
	// controller.
	r.patchStatusAfterCreate(ctx, stored, latest)

	rlog.Enter("rm.ReadOne")
	observed, err := rm.ReadOne(ctx, latest)
	rlog.Exit("rm.ReadOne", err)
	if err != nil {
		if err == ackerr.NotFound {
			// Some eventually-consistent APIs return a 404 from a
			// ReadOne operation immediately after a successful
			// Create operation. In these exceptional cases
			// we retry the ReadOne operation with a backoff
			// until we get the expected 200 from the ReadOne.
			rlog.Enter("rm.delayedReadOneAfterCreate")
			observed, err = r.delayedReadOneAfterCreate(ctx, rm, latest)
			rlog.Exit("rm.delayedReadOneAfterCreate", err)
			if err != nil {
				return latest, err
			}
		} else {
			return latest, err
		}
	}

	// Take the status from the latest ReadOne
	latest.SetStatus(observed)

	// Ensure that we are patching any changes to the annotations/metadata and
	// the Spec that may have been set by the resource manager's successful
	// Create call above.
	latest, err = r.patchResourceMetadataAndSpec(ctx, rm, desired, latest)
	if err != nil {
		return latest, err
	}
	if postCreateErr != nil {
		// Requeue so the update path retries what failed after the create.
		err = postCreateErr
		return latest, err
	}
	rlog.Info("created new resource")

	return latest, nil
}

// patchStatusAfterCreate patches the status of the CR with that of latest, the
// resource that Create returned, and retries on errors that may pass.
//
// Otherwise the status of a new resource reaches the CR only at the end of the
// reconcile: after ReadOne, which retries for up to backoffReadOneTimeout on
// eventually consistent APIs, and after the metadata and spec patch. A
// controller that stopped before then, killed, out of memory or on a node that
// was lost, left a resource in AWS whose identifier the CR did not have, and
// the next reconcile created it again.
//
// stored is the CR with the status the API server holds. The conditions are
// left out: they are those of the previous reconcile until the end of this
// one. Once the patch succeeds, stored's status is set to what it wrote, so
// that the status patch at the end of the reconcile, which is computed from
// stored, also writes back any field that ReadOne returns to its earlier value,
// such as a state that Create reported as pending.
//
// A failure is only logged: the status patch at the end of the reconcile tries
// again. When the failure does not show that the API server rejected the
// patch, such as a timeout or a dropped connection, the patch may have been
// applied all the same, and stored's status is read again from the API server;
// failing that, or when statusAfterCreateTimeout has run out, it is emptied, so
// that the status patch at the end of the reconcile writes every field that is
// set.
func (r *resourceReconciler) patchStatusAfterCreate(
	ctx context.Context,
	stored acktypes.AWSResource,
	latest acktypes.AWSResource,
) {
	rlog := ackrtlog.FromContext(ctx)
	written := stored.DeepCopy()
	setStatusWithoutConditions(written, latest)

	// Not canceled with ctx: a shutdown is when this patch matters most.
	// statusAfterCreateTimeout limits it instead.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusAfterCreateTimeout)
	defer cancel()
	// Any attempt counts, not only the last: an earlier one may have been
	// applied before a later one was rejected.
	maybeApplied := false
	var lastErr error
	// Unlike retry.OnError, the waits between attempts end with ctx too.
	err := wait.ExponentialBackoffWithContext(ctx, statusAfterCreateBackoff,
		func(ctx context.Context) (bool, error) {
			// Not through patchResourceStatus: patchObject drops the
			// deadline of ctx, and retry.RetryOnConflict returns nil for an
			// error that wraps a context error, so a patch cut at the
			// deadline would look applied.
			err := r.kc.Status().Patch(ctx,
				written.DeepCopy().RuntimeObject(),
				client.MergeFrom(stored.DeepCopy().RuntimeObject()),
			)
			if apierrors.IsNotFound(err) {
				// The CR is gone: there is nothing to patch.
				return true, nil
			}
			if err != nil && !isRejectedPatch(err) {
				maybeApplied = true
			}
			if err != nil && isTransientAPIError(err) {
				lastErr = err
				return false, nil
			}
			return err == nil, err
		},
	)
	if wait.Interrupted(err) && lastErr != nil {
		err = lastErr
	}
	if err == nil {
		setStatusWithoutConditions(stored, written)
		return
	}
	rlog.Info(
		"unable to patch the status right after create, the end of the reconcile tries again",
		"error", err.Error(),
	)
	if !maybeApplied {
		return
	}
	current, err := r.getAWSResource(ctx, ctrlrt.Request{
		NamespacedName: types.NamespacedName{
			Namespace: stored.MetaObject().GetNamespace(),
			Name:      stored.MetaObject().GetName(),
		},
	})
	if err != nil {
		rlog.Info(
			"unable to read the status after a failed patch, the end of the reconcile writes all of it",
			"error", err.Error(),
		)
		current = r.rd.ResourceFromRuntimeObject(r.rd.EmptyRuntimeObject())
	}
	setStatusWithoutConditions(stored, current)
}

// isRejectedPatch returns true if err shows that the API server did not apply
// the patch: a 4xx status other than 408 and 429.
func isRejectedPatch(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= 400 && code < 500 &&
		code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// isTransientAPIError returns true if err, returned by the Kubernetes API
// server or on the way to it, may pass when the request is sent again.
func isTransientAPIError(err error) bool {
	return apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsInternalError(err) ||
		utilnet.IsConnectionRefused(err) ||
		utilnet.IsConnectionReset(err) ||
		utilnet.IsHTTP2ConnectionLost(err) ||
		utilnet.IsProbableEOF(err) ||
		utilnet.IsTimeout(err)
}

// delayedReadOneAfterCreate is a helper function called when a ReadOne call
// fails with a 404 error right after a Create call. It uses a backoff/retry
// mechanism to retrieve the observed state right after a readone call.
func (r *resourceReconciler) delayedReadOneAfterCreate(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.delayedReadOneAfterCreate")
	defer func() {
		exit(err)
	}()

	bo := backoff.NewExponentialBackOff()
	bo.MaxElapsedTime = backoffReadOneTimeout
	// Stop at once when ctx is canceled, for example when the shutdown grace
	// period has passed, so the created resource is still patched to the
	// status before the controller Pod is killed.
	ticker := backoff.NewTicker(backoff.WithContext(bo, ctx))
	attempts := 0

	var observed acktypes.AWSResource

	for range ticker.C {
		attempts++

		rlog.Enter(fmt.Sprintf("rm.ReadOne (attempt %d)", attempts))
		observed, err = rm.ReadOne(ctx, res)
		rlog.Exit(fmt.Sprintf("rm.ReadOne (attempt %d)", attempts), err)
		if err == nil || err != ackerr.NotFound {
			ticker.Stop()
			break
		}
	}
	if err != nil {
		return res, ackerr.NewReadOneFailAfterCreate(attempts)
	}
	return observed, nil
}

// setStatusWithoutConditions copies src's status onto dst, keeping dst's own
// conditions.
//
// Status holds both service-reported state and ACK's conditions, and SetStatus
// replaces the whole struct, so it cannot adopt observed state without also
// adopting src's conditions. Neither side's conditions belong in the result:
// adopting src's suppresses recomputation, since resetConditions clears
// conditions each reconcile so ensureConditions can rebuild them and
// ensureConditions only runs while Synced is nil; dropping dst's loses
// conditions set after resetConditions, notably ACK.ReferencesResolved.
//
// src is deep-copied so the two do not share status pointers.
func setStatusWithoutConditions(dst, src acktypes.AWSResource) {
	conditions := dst.Conditions()
	dst.SetStatus(src.DeepCopy())
	dst.ReplaceConditions(conditions)
}

// ensureReferences restores onto `latest` the cross-resource reference (*Ref)
// fields it is missing, taking them from `desired`. Only reference fields are
// written; every concrete value still comes from the service. See
// acktypes.ReferenceEnsurer for why they go missing and which shapes are covered.
//
// Called on what a resource manager returns from Create and from Update: the two
// paths where the object about to be patched back was rebuilt from an API response
// while the patch base is still the resource the user declared.
//
// The source is `desired`, never the copy handed to the manager, because a manager
// may mutate what it is given -- apigateway's ApiKey sdkUpdate assigns
// desired.ko.Spec.StageKeys straight from the response. It runs before the error is
// inspected, because a manager may return a resource alongside a requeue error
// while an asynchronous operation is in flight, and that object reaches the caller
// either way.
//
// Deliberately not called on AdoptionPolicy_Adopt (see that branch), nor on the
// late-initialization patch, whose base is the AWS-observed object and carries no
// references, nor in deleteResource, where the CR is removed immediately afterwards.
//
// Returns `latest` unchanged when either object is nil, or when the resource
// manager does not implement the optional interface -- which is every controller
// generated before it existed.
func (r *resourceReconciler) ensureReferences(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) acktypes.AWSResource {
	rlog := ackrtlog.FromContext(ctx)
	if ackcompare.IsNil(desired) || ackcompare.IsNil(latest) {
		return latest
	}
	e, ok := rm.(acktypes.ReferenceEnsurer)
	if !ok {
		// Logged so a reference that was expected to be restored and was not can be
		// told apart from one the generated method deliberately skips.
		rlog.Debug("resource manager does not implement ReferenceEnsurer; " +
			"skipping reference restoration")
		return latest
	}
	rlog.Enter("rm.EnsureReferences")
	out := e.EnsureReferences(desired, latest)
	rlog.Exit("rm.EnsureReferences", nil)
	return out
}

// updateResource calls one or more AWS APIs to modify the backend AWS resource
// and patches the CR's Metadata and Spec back to the Kubernetes API.
//
// When the backend resource creation fails, we return an error along with the
// latest observed state of the CR, and the HandleReconcileError wrapper
// ensures that the CR's Status is patched back to the Kubernetes API. This is
// done in order to ensure things like Conditions are appropriately saved on
// the resource.
//
// The function returns a copy of the CR that has most recently been patched
// back to the Kubernetes API.
func (r *resourceReconciler) updateResource(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) (updated acktypes.AWSResource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.updateResource")
	defer func() {
		exit(err)
	}()
	updated = latest

	// Ensure the resource is managed
	if err = r.failOnResourceUnmanaged(ctx, latest); err != nil {
		return latest, err
	}

	// If the IgnoreFieldDrift feature is enabled and the resource carries
	// the ignore-field-drift annotation, merge the observed (latest) values for
	// the ignored fields into a copy of desired. The merged copy is used for
	// delta computation and the Update call so that drift on ignored fields does
	// not drive an Update. The stored CR is never mutated.
	// A malformed ignore-field-drift annotation is rejected as a terminal error
	// earlier in Sync (before create/update), so by the time we reach here the
	// paths are known syntactically valid; no need to re-check.
	// Hand Update a copy, never the stored `desired` itself. ACK permits a
	// resource manager's Update to return the object it was given, and several
	// hand-written customUpdate implementations do. Were that object `desired`,
	// it would also be the base of the status merge patch in
	// patchResourceStatus: base and target identical, patch empty, and any
	// status the manager just set silently dropped.
	reconcileDesired := desired.DeepCopy()
	if r.cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) &&
		HasIgnoreFieldDrift(desired) {
		// Transform the copy, not `desired`: applyIgnoredFields returns its first
		// argument unchanged on several paths, so passing the copy keeps the
		// invariant above regardless of path, and avoids a second deep copy.
		merged, mergeErr := applyIgnoredFields(reconcileDesired, latest, r.cfg.FeatureGates)
		if mergeErr != nil {
			rlog.Info(
				"failed to apply ignore-field-drift annotation; "+
					"reconciling authoritatively",
				"error", mergeErr.Error(),
			)
		} else {
			reconcileDesired = merged
			r.logIgnoredFieldDrift(ctx, desired, latest)
		}
	}
	// Reconcile against observed state: `desired` carries the status last
	// persisted to etcd, `latest` what the service reports now. After the branch
	// above so it holds whatever applyIgnoredFields returned; that function
	// preserves status today but does not promise to.
	setStatusWithoutConditions(reconcileDesired, latest)

	// Check to see if the latest observed state already matches the
	// desired state and if not, update the resource
	delta := r.filteredDelta(reconcileDesired, latest)
	if delta.DifferentAt("Spec") {
		rlog.Info(
			"desired resource state has changed",
			"diff", delta.Differences,
		)
		rlog.Enter("rm.Update")
		updated, err = rm.Update(ctx, reconcileDesired, latest, delta)
		rlog.Exit("rm.Update", err, "latest", latest)

		// `desired`, not `reconcileDesired`; before the error check. See ensureReferences.
		updated = r.ensureReferences(ctx, rm, desired, updated)

		if err != nil {
			return updated, err
		}
		// Ignore-field-drift, RETAIN write-back: the anti-clobber merge
		// above placed the AWS-observed value for each ignored field into the
		// update request. Now that the Update has completed, copy the user's
		// declared value for each ignored field back into `updated` so that the
		// subsequent patch persists the declared value (not the AWS value) to
		// the CR spec. This is a log-and-continue path: a restore error must not
		// fail the reconcile.
		if r.cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) &&
			HasIgnoreFieldDrift(desired) {
			if rErr := restoreIgnoredFields(
				updated, desired,
				IgnoreFieldDriftPaths(desired),
				r.cfg.FeatureGates,
			); rErr != nil {
				rlog.Info(
					"failed to restore declared values for ignore-field-drift "+
						"fields; continuing",
					"error", rErr.Error(),
				)
			}
		}
		// Ensure that we are patching any changes to the annotations/metadata and
		// the Spec that may have been set by the resource manager's successful
		// Update call above.
		if IsAdopted(latest) {
			r.rd.MarkAdopted(updated)
		}
		updated, err = r.patchResourceMetadataAndSpec(ctx, rm, desired, updated)
		if err != nil {
			return updated, err
		}
		rlog.Info("updated resource")
	}
	return updated, nil
}

// lateInitializeResource calls AWSResourceManager.LateInitialize() method and
// returns the AWSResource with late initialized fields.
//
// When the late initialization is delayed for an AWSResource, an error is returned
// with specific requeue delay to attempt lateInitialization again.
//
// This method also adds an annotation to K8s CR, indicating the number of
// late initialization attempts to correctly calculate exponential backoff delay
//
// This method also adds Condition to CR's status indicating status of late initialization.
func (r *resourceReconciler) lateInitializeResource(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.lateInitializeResource")
	defer func() {
		exit(err)
	}()

	rlog.Enter("rm.LateInitialize")
	lateInitializedLatest, err := rm.LateInitialize(ctx, latest)
	rlog.Exit("rm.LateInitialize", err)
	// Always patch after late initialize because some fields may have been initialized while
	// others require a retry after some delay.
	// This patching does not hurt because if there is no diff then 'patchResourceMetadataAndSpec'
	// acts as a no-op.
	if ackcompare.IsNotNil(lateInitializedLatest) {
		// The patch base is normally `latest` (the resource passed into
		// LateInitialize). For a NON-ignored late-init field this is correct:
		// `latest` carries the user's declared spec (the unset field), the
		// generated LateInitialize populates the field on the returned object
		// only, so the MergeFrom(latest) patch contains the new value and it is
		// persisted to the stored CR.
		//
		// For an ignore-field-drift field, however, the value may already be
		// present on `latest` (e.g. the read path populated spec.X from AWS, so
		// LateInitialize was a no-op for that field) while the DECLARED CR left
		// it unset. With `latest` as the base, the base and target agree on the
		// ignored path, the MergeFrom diff is empty, and the late-initialized
		// (AWS-defaulted) value never reaches the stored CR. "Late-init wins"
		// requires persisting that value once. To do so, rebase the ignored
		// late-init paths onto the DECLARED `desired` so the patch base reflects
		// the stored (unset) state and the MergeFrom diff carries the value.
		base := latest
		if r.cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) &&
			ackcompare.IsNotNil(desired) &&
			HasIgnoreFieldDrift(desired) {
			rebased, rebaseErr := rebaseIgnoredFieldsForPersist(
				latest, desired, lateInitializedLatest,
				IgnoreFieldDriftPaths(desired),
				r.cfg.FeatureGates,
			)
			if rebaseErr != nil {
				rlog.Info(
					"failed to rebase ignore-field-drift late-init paths onto "+
						"declared spec; using observed base",
					"error", rebaseErr.Error(),
				)
			} else {
				base = rebased
			}
		}
		var patchErr error
		lateInitializedLatest, patchErr = r.patchResourceMetadataAndSpec(ctx, rm, base, lateInitializedLatest)
		// Throw the patching error if reconciler is unable to patch the resource with late initializations
		if patchErr != nil {
			err = patchErr
		}
	}
	return lateInitializedLatest, err
}

// getPatchDocument returns a JSON string containing the object that will be
// patched in the Kubernetes API server.
//
// NOTE(jaypipes): Because the Kubernetes API server's server-side apply
// functionality introduces an enormous amount of verbose annotations in the
// resource metadata, and because those annotations are pretty unhelpful to
// ACK, we strip all that stuff out of the returned patch document.
func getPatchDocument(
	patch client.Patch,
	obj client.Object, // the diff of this will be represented in the patch
) string {
	js, _ := patch.Data(obj)
	var m map[string]interface{}
	_ = json.Unmarshal(js, &m)
	if md, ok := m["metadata"]; ok {
		// Strip out managedFields stuff, since it's super verbose and
		// doesn't offer any value to us (since we don't use server-side
		// apply
		if mv, ok := md.(map[string]interface{}); ok {
			if _, ok := mv["managedFields"]; ok {
				delete(mv, "managedFields")
			}
		}
	}
	js, _ = json.Marshal(m)
	return string(js)
}

// patchResourceMetadataAndSpec patches the custom resource in the Kubernetes
// API to match the supplied latest resource's metadata and spec.
//
// NOTE(redbackthomson): This method returns an updated version of the latest
// parameter. This version has an updated metadata.resourceVersion, which is
// incremented in the process of calling Patch. This is intentional, because
// without updating the resource's metadata.resourceVersion, the resource cannot
// be passed to Patch again later in the reconciliation if Patch is called with
// the Optimistic Locking option.
//
// See https://github.com/kubernetes-sigs/controller-runtime/blob/165a8c869c4388b861c7c91cb1e5330f6e07ee16/pkg/client/patch.go#L81-L84
// for more information.
func (r *resourceReconciler) patchResourceMetadataAndSpec(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.patchResourceMetadataAndSpec")
	defer func() {
		exit(err)
	}()

	// Remove resolved references from the objects before patching
	desiredCleaned := rm.ClearResolvedReferences(desired)
	latestCleaned := rm.ClearResolvedReferences(latest)

	// Filter system tags from both sides before computing the patch.
	// This prevents controller-injected tags (services.k8s.aws/*) and
	// AWS-managed tags (aws:*) from being persisted to the CR spec.
	rm.FilterSystemTags(desiredCleaned, r.cfg.ResourceTagKeys)
	rm.FilterSystemTags(latestCleaned, r.cfg.ResourceTagKeys)

	equalMetadata, err := ackcompare.MetaV1ObjectEqual(desiredCleaned.MetaObject(), latestCleaned.MetaObject())
	if err != nil {
		return latest, err
	}
	// r.filteredDelta strips differences on ignore-field-drift fields. That
	// filtering is correct for the "should I call AWS Update?" and
	// requeue/synced decisions, but it is WRONG as the gate for skipping THIS
	// patch: on a write-back (e.g. late-init set spec.path="/"), the only
	// difference between the patch base (desiredCleaned) and the
	// to-be-persisted object (latestCleaned) may be on an ignored field. A
	// filtered delta reports "no difference", so we would skip the patch and
	// lose the late-initialized (and retained) value.
	//
	// To fix this without reintroducing drift churn, additionally treat the
	// resource as needing a patch when an ignored field's value actually differs
	// between the patch base and the to-be-persisted object (computed WITHOUT
	// the generated filter, via a direct unstructured per-path comparison). This
	// fires the patch exactly when a new value (e.g. from late-init) must be
	// persisted, and stays a no-op for steady-state ignored-field drift, where
	// the patch base and target already agree on the ignored field.
	//
	// Mock-safe: the unstructured comparison is only reached when the resource
	// carries the ignore-field-drift annotation, which in tests is always an
	// unstructured-backed resource (never the testify mocks, which carry no such
	// annotation and whose RuntimeObject cannot be converted to unstructured).
	ignoredNeedsPersist := r.ignoredFieldNeedsPersist(desiredCleaned, latestCleaned)
	if equalMetadata && !ignoredNeedsPersist &&
		!r.filteredDelta(desiredCleaned, latestCleaned).DifferentAt("Spec") {
		rlog.Debug("no difference found between metadata and spec for desired and latest object.")
		return latest, nil
	}

	rlog.Enter("kc.Patch (metadata + spec)")
	lorig := latestCleaned.DeepCopy()
	patch := client.MergeFrom(desiredCleaned.RuntimeObject())

	err = patchMetadataAndSpec(ctx, r.kc, latestCleaned.RuntimeObject(), patch)

	if err == nil {
		if rlog.IsDebugEnabled() {
			js := getPatchDocument(patch, lorig.RuntimeObject())
			rlog.Debug("patched resource metadata + spec", "json", js)
		}
	}
	// The call to Patch() above ends up setting the latest variable's Status
	// to the value of the desired variable's Status. We do not want this
	// behaviour; instead, we want to keep latest's original Status value.
	latestCleaned.SetStatus(lorig)
	rlog.Exit("kc.Patch (metadata + spec)", err)
	return latestCleaned, err
}

// patchResourceStatus patches the custom resource in the Kubernetes API to
// match the supplied latest resource.
//
// NOTE(jaypipes): We make a copy of both desired and latest parameters to
// avoid mutating either
func (r *resourceReconciler) patchResourceStatus(
	ctx context.Context,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.patchResourceStatus")
	defer func() {
		exit(err)
	}()

	rlog.Enter("kc.Patch (status)")
	dobj := desired.DeepCopy().RuntimeObject()
	lobj := latest.DeepCopy().RuntimeObject()
	patch := client.MergeFrom(dobj)

	err = patchStatus(ctx, r.kc, r.apiReader, lobj, patch, rlog)

	if err == nil {
		if rlog.IsDebugEnabled() {
			js := getPatchDocument(patch, lobj)
			rlog.Debug("patched resource status", "json", js)
		}
	} else if apierrors.IsNotFound(err) {
		// reset the NotFound error so it is not printed in controller logs
		// providing false positive error
		err = nil
	}
	rlog.Exit("kc.Patch (status)", err)
	return err
}

// preDeleteSync reconciles spec differences between the desired CR state
// and the observed AWS resource state before deletion. This ensures fields
// like DeletionProtectionEnabled are updated on the AWS resource before the
// Delete API call. If the update fails, the error is returned and deletion
// is not attempted — the reconcile loop will requeue and retry.
func (r *resourceReconciler) preDeleteSync(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	observed acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	rlog := ackrtlog.FromContext(ctx)
	rlog.Enter("r.preDeleteSync")
	defer rlog.Exit("r.preDeleteSync", nil)

	// Only run pre-delete sync if the descriptor implements the
	// DeltaForPreDelete interface. This interface produces a delta that
	// includes fields marked with compare.is_ignored (e.g.
	// DeletionProtectionEnabled). Without it, the standard Delta is
	// already handled by the normal Sync flow, so there is nothing
	// extra to reconcile before deletion.
	pdrd, ok := r.rd.(acktypes.AWSResourceDescriptorWithPreDeleteDelta)
	if !ok {
		return observed, nil
	}
	delta, merged := pdrd.DeltaForPreDelete(desired, observed)

	if !delta.DifferentAt("Spec") {
		return observed, nil
	}

	rlog.Info(
		"pre-delete sync: detected spec differences, updating before delete",
		"diff", delta.Differences,
	)

	// merged is a deep copy of observed with only the fields that differ
	// in the delta overwritten from desired. This ensures rm.Update only
	// changes the fields that DeltaForPreDelete detected as different
	// while all other fields retain their current AWS values.
	updated, err := rm.Update(ctx, merged, observed, delta)
	if err != nil {
		return observed, err
	}
	return updated, nil
}

// deleteResource ensures that the supplied AWSResource's backing API resource
// is destroyed along with all child dependent resources.
//
// Returns a copy of the resource with the latest state either right before
// deletion OR after a failed attempted deletion.
func (r *resourceReconciler) deleteResource(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	current acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	// TODO(jaypipes): Handle all dependent resources. The AWSResource
	// interface needs to get some methods that return schema relationships,
	// first though
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.deleteResource")
	defer func() {
		exit(err)
	}()

	rlog.Enter("rm.ReadOne")
	observed, err := rm.ReadOne(ctx, current)
	rlog.Exit("rm.ReadOne", err)
	if err != nil {
		if err == ackerr.NotFound {
			// If the aws resource is not found, remove finalizer
			return current, r.setResourceUnmanaged(ctx, rm, current)
		}
		return current, err
	}
	// Pre-delete sync: reconcile spec differences before deletion.
	// This ensures fields like DeletionProtectionEnabled are synced
	// to AWS before the Delete call. If the sync fails, we return the
	// error immediately — the reconcile loop will requeue and retry.
	observed, err = r.preDeleteSync(ctx, rm, current, observed)
	if err != nil {
		return observed, err
	}

	// A generated Delete does not copy the resource it receives, and delete
	// hooks may change it in place: CloudFront's Distribution sets Enabled to
	// false on it before disabling the distribution. Keep a copy taken before
	// the call to compute the patch below against.
	beforeDelete := observed.DeepCopy()
	rlog.Enter("rm.Delete")
	latest, err := rm.Delete(ctx, observed)
	rlog.Exit("rm.Delete", err)
	if ackcompare.IsNotNil(latest) {
		// The Delete operation may be asynchronous and the resource manager
		// may have set a Spec field or metadata on the CR during `rm.Delete`,
		// so we make sure to save any of those Spec/Metadata changes here.
		//
		// The patch is computed against `beforeDelete`, the resource rm.Delete
		// received as it was before the call, so it carries only what
		// rm.Delete changed, in place or on the resource it returned. That
		// resource holds the state read from AWS: computed against `current`,
		// the patch would write that state over the user's spec on every
		// failed or asynchronous delete, since a failing Delete returns the
		// resource it was given.
		//
		// NOTE(jaypipes): The `HandleReconcilerError` wrapper *always* saves
		// any changes to Status fields that may have been made by the resource
		// manager if the returned `latest` resource is non-nil, so we don't
		// have to worry about saving status stuff here.
		latest, _ = r.patchResourceMetadataAndSpec(ctx, rm, beforeDelete, latest)
	}
	if err != nil {
		// NOTE: Delete() implementations that have asynchronously-completing
		// deletions should return a RequeueNeededAfter.
		return latest, err
	}

	// Now that external AWS service resources have been appropriately cleaned
	// up, we remove the finalizer representing the CR is managed by ACK,
	// allowing the CR to be deleted by the Kubernetes API server
	if ackcompare.IsNotNil(latest) {
		err = r.setResourceUnmanaged(ctx, rm, latest)
	} else {
		err = r.setResourceUnmanaged(ctx, rm, current)
	}
	if err == nil {
		rlog.Info("deleted resource")
	}

	return latest, err
}

// setResourceManaged marks the underlying CR in the supplied AWSResource with
// a finalizer that indicates the object is under ACK management and will not
// be deleted until that finalizer is removed (in setResourceUnmanaged())
func (r *resourceReconciler) setResourceManaged(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.setResourceManaged")
	defer func() {
		exit(err)
	}()

	orig := res.DeepCopy().RuntimeObject()
	r.rd.MarkManaged(res)
	res, err = r.patchResourceMetadataAndSpec(ctx, rm, r.rd.ResourceFromRuntimeObject(orig), res)
	if err != nil {
		return err
	}
	rlog.Debug("marked resource as managed")
	return nil
}

// setResourceManagedAndAdopted marks the underlying CR in the supplied AWSResource with
// a finalizer and adopted annotation that indicates the object is under ACK management and will not
// be deleted until that finalizer is removed (in setResourceUnmanaged())
//
// The observed Status (from ReadOne) is persisted BEFORE the finalizer and
// adopted annotation. Metadata and status are separate subresources, so the
// two writes cannot be atomic; ordering status first means a failure or
// crash between them leaves the resource unadopted, and the next reconcile
// re-enters the adoption path and retries. The reverse order can persist
// adopted=true with an empty Status, after which NeedAdoption is false and
// the discovered Status is never recovered.
func (r *resourceReconciler) setResourceManagedAndAdopted(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.setResourceManagedAndAdopted")
	defer func() {
		exit(err)
	}()

	if err = r.patchResourceStatus(ctx, desired, res); err != nil {
		return err
	}

	orig := res.DeepCopy().RuntimeObject()
	r.rd.MarkManaged(res)
	r.rd.MarkAdopted(res)
	res, err = r.patchResourceMetadataAndSpec(ctx, rm, r.rd.ResourceFromRuntimeObject(orig), res)
	if err != nil {
		return err
	}
	rlog.Debug("marked resource as managed and adopted")
	return nil
}

// setResourceUnmanaged removes a finalizer from the underlying CR in the
// supplied AWSResource that indicates the object is under ACK management. This
// allows the CR to be deleted by the Kubernetes API server.
func (r *resourceReconciler) setResourceUnmanaged(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) error {
	if !r.rd.IsManaged(res) {
		return nil
	}

	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.setResourceUnmanaged")
	defer func() {
		exit(err)
	}()

	orig := res.DeepCopy().RuntimeObject()
	r.rd.MarkUnmanaged(res)
	res, err = r.patchResourceMetadataAndSpec(ctx, rm, r.rd.ResourceFromRuntimeObject(orig), res)
	if err != nil {
		return err
	}
	rlog.Debug("removed resource from management")
	return nil
}

// failOnResourceUnmanaged ensures that the underlying CR in the supplied
// AWSResource has a finalizer. If it does not, it will set a Terminal condition
// and return with an error
func (r *resourceReconciler) failOnResourceUnmanaged(
	ctx context.Context,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}

	condition.SetTerminal(res, corev1.ConditionTrue, &condition.NotManagedMessage, &condition.NotManagedReason)
	return ackerr.Terminal
}

// getAWSResource returns an AWSResource representing the requested Kubernetes
// namespaced object
// NOTE: this method makes direct call to k8s apiserver. Currently this method
// is only invoked once per reconciler loop. For future use, Take care of k8s
// apiserver rate limit if calling this method more than once per reconciler
// loop.
func (r *resourceReconciler) getAWSResource(
	ctx context.Context,
	req ctrlrt.Request,
) (acktypes.AWSResource, error) {
	ro := r.rd.EmptyRuntimeObject()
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
	if ro != nil && ro.GetObjectKind() != nil {
		ro.GetObjectKind().SetGroupVersionKind(r.rd.GroupVersionKind())
	}
	return r.rd.ResourceFromRuntimeObject(ro), nil
}

// handleRequeues examines the supplied latest observed resource state and
// triggers a requeue for reconciling the resource when certain events occur
// (or when nothing occurs and the resource manager for that kind of resource
// indicates the resource should be repeatedly reconciled)
func (r *resourceReconciler) handleRequeues(
	ctx context.Context,
	latest acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	if ackcompare.IsNotNil(latest) {
		rlog := ackrtlog.FromContext(ctx)
		for _, condition := range latest.Conditions() {
			if condition.Type != ackv1alpha1.ConditionTypeResourceSynced {
				continue
			}
			// The code below only executes for "ConditionTypeResourceSynced"
			if condition.Status == corev1.ConditionTrue {
				rlog.Debug("requeuing", "after", r.resyncPeriod)
				return latest, requeue.NeededAfter(nil, r.resyncPeriod)
			} else {
				rlog.Debug(
					"requeueing resource after finding resource synced condition false",
				)
				return latest, requeue.NeededAfter(
					ackerr.TemporaryOutOfSync, requeue.DefaultRequeueAfterDuration)
			}
		}
	}
	return latest, nil
}

// HandleReconcileError will handle errors from reconcile handlers, which
// respects runtime errors.
//
// If the `latest` parameter is not nil, this function will ALWAYS patch the
// latest Status fields back to the Kubernetes API.
func (r *resourceReconciler) HandleReconcileError(
	ctx context.Context,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
	err error,
) (ctrlrt.Result, error) {
	if ackcompare.IsNotNil(latest) {
		// The reconciliation loop may have returned an error, but if latest is
		// not nil, there may be some changes available in the CR's Status
		// struct (example: Conditions), and we want to make sure we save those
		// changes before proceeding
		//
		// PatchStatus even when resource is unmanaged. This helps in setting
		// conditions when resolving resource-reference fails, which happens
		// before resource is marked as managed.
		// It is okay to patch status when resource is not present due to deletion
		// because a NotFound error is thrown which will be ignored.
		// TODO(jaypipes): A failed patch is ignored here, except for
		// ackerr.Terminal below; there may be a more robust way to handle
		// failures of the patch for the other results.
		patchErr := r.patchResourceStatus(ctx, desired, latest)
		// A resource that ends with ackerr.Terminal is not requeued, and only
		// this patch stores the ACK.Terminal condition that says why. If it
		// fails, return its error, so the reconcile is retried until the
		// condition is stored.
		if patchErr != nil && err == ackerr.Terminal {
			return ctrlrt.Result{}, patchErr
		}
	}
	if err == nil || err == ackerr.Terminal {
		return ctrlrt.Result{}, nil
	}
	rlog := ackrtlog.FromContext(ctx)

	var requeueNeededAfter *requeue.RequeueNeededAfter
	if errors.As(err, &requeueNeededAfter) {
		after := requeueNeededAfter.Duration()
		if wrappedError := requeueNeededAfter.Unwrap(); wrappedError != nil {
			rlog.Debug(
				"requeue needed after error",
				"error", wrappedError,
				"after", after,
			)
		} else {
			rlog.Debug("requeueing", "after", after)
		}
		return ctrlrt.Result{RequeueAfter: after}, nil
	}

	var requeueNeeded *requeue.RequeueNeeded
	if errors.As(err, &requeueNeeded) {
		if wrappedError := requeueNeeded.Unwrap(); wrappedError != nil {
			rlog.Debug(
				"requeue needed after error",
				"error", wrappedError,
			)
		} else {
			rlog.Debug("requeueing immediately")
		}
		return ctrlrt.Result{Requeue: true}, nil
	}

	return ctrlrt.Result{}, err
}

// getOwnerAccountID returns the AWS account that owns the supplied resource.
// The function looks first to the default AWS account ID associated with the
// Kubernetes Namespace in which the CR was created, followed by the common
// `status.ackResourceMetadata` object, and finally the AWS Account in which the
// IAM Role that the service controller is in.
//
// This function is also returning a boolean stating whether the account ID
// is retrieved from the namespace annotations. This information is used to
// determine whether a role ARN should be assumed to manage the resource,
// which is typically found in the CARM ConfigMap.
//
// If the returned boolean is true, it means that the resource is owned by
// a different account than the controller's default account ID, and the
// controller should lookup the CARM ConfigMap.
func (r *resourceReconciler) getOwnerAccountID(
	res acktypes.AWSResource,
) (ackv1alpha1.AWSAccountID, bool) {
	// look for owner account id in the namespace annotations
	namespace := res.MetaObject().GetNamespace()
	accID, ok := r.carmCache.Namespaces.GetOwnerAccountID(namespace)
	if ok {
		return ackv1alpha1.AWSAccountID(accID), true
	}

	controllerAccountID := ackv1alpha1.AWSAccountID(r.cfg.AccountID)
	// look for owner account id in the resource status
	acctID := res.Identifiers().OwnerAccountID()
	if acctID != nil {
		return *acctID, *acctID != controllerAccountID
	}

	// use controller configuration
	return controllerAccountID, false
}

// getTeamID gets the team-id from the namespace annotation.
func (r *resourceReconciler) getTeamID(
	res acktypes.AWSResource,
) ackv1alpha1.TeamID {
	// look for team ID in the namespace annotations
	namespace := res.MetaObject().GetNamespace()
	namespacedTeamID, ok := r.carmCache.Namespaces.GetTeamID(namespace)
	if ok {
		return ackv1alpha1.TeamID(namespacedTeamID)
	}
	return ackv1alpha1.TeamID("")
}

// getRoleARN returns the Role ARN that should be assumed for the given accountID or teamID,
// from the appropriate configmap, in order to manage the resources.
func (r *resourceReconciler) getRoleARN(id string, cacheName string) (ackv1alpha1.AWSResourceName, error) {
	var cache *ackrtcache.CARMMap
	switch cacheName {
	case ackrtcache.ACKRoleTeamMap:
		cache = r.carmCache.Teams
	case ackrtcache.ACKRoleAccountMap:
		cache = r.carmCache.Accounts
	default:
		return "", fmt.Errorf("invalid cache name: %s", cacheName)
	}

	if r.cfg.FeatureGates.IsEnabled(featuregate.ServiceLevelCARM) {
		// use service level roleARN if present
		serviceID := r.sc.GetMetadata().ServiceAlias + "." + id
		if roleARN, err := cache.GetValue(serviceID); err == nil {
			return ackv1alpha1.AWSResourceName(roleARN), nil
		}
	}

	// otherwise use account/team level roleARN
	roleARN, err := cache.GetValue(id)
	if err != nil {
		return "", fmt.Errorf("retrieving role ARN for account/team ID %q from %q configmap: %v", id, cacheName, err)
	}
	return ackv1alpha1.AWSResourceName(roleARN), nil
}

// getRegion returns the region the resource exists in, or if the resource
// has yet to be created, the region the resource *should* be created in.
//
// If the resource has not yet been created, we look for the AWS region
// in the following order of precedence:
//   - The resource's `services.k8s.aws/region` annotation, if present
//   - The resource's Namespace's `services.k8s.aws/region` annotation, if present
//   - The controller's `--aws-region` CLI flag
func (r *resourceReconciler) getRegion(
	res acktypes.AWSResource,
) ackv1alpha1.AWSRegion {
	// first try to get the region from the status.resourceMetadata
	metadataRegion := res.Identifiers().Region()
	if metadataRegion != nil {
		return *metadataRegion
	}

	// look for region in CR metadata annotations
	resAnnotations := res.MetaObject().GetAnnotations()
	region, ok := resAnnotations[ackv1alpha1.AnnotationRegion]
	if ok {
		return ackv1alpha1.AWSRegion(region)
	}

	// look for default region in namespace metadata annotations
	ns := res.MetaObject().GetNamespace()
	defaultRegion, ok := r.carmCache.Namespaces.GetDefaultRegion(ns)
	if !ok {
		defaultRegion, ok = r.irsCache.Namespaces.GetDefaultRegion(ns)
	}
	if ok {
		return ackv1alpha1.AWSRegion(defaultRegion)
	}

	// use controller configuration region
	return ackv1alpha1.AWSRegion(r.cfg.Region)
}

// getDeletionPolicy returns the resource's deletion policy based on the default
// behaviour or any other overriding annotations.
//
// We look for the deletion policy in the annotations based on the following
// precedence:
//   - The resource's `services.k8s.aws/deletion-policy` annotation, if present
//   - The resource's Namespace's `{service}.services.k8s.aws/deletion-policy` annotation, if present
//   - The controller's `--deletion-policy` CLI flag
//
// The namespace annotation is read from r.deletionPolicyNamespaces, a running
// namespace informer cache chosen by the service controller, when that cache
// knows the namespace. Otherwise (no cache can run, for example with a single
// --watch-namespace, the cache is not synced yet, or the namespace is ignored
// by the cache) the Namespace is read directly from the API server. Reading a
// single Namespace only needs `get` on `namespaces` in that namespace, which a
// namespaced Role can grant.
//
// If the controller is not allowed to read the Namespace, the namespace
// annotation is ignored (logged) and the `--deletion-policy` flag applies; the
// same applies if the Namespace no longer exists. Any other error is returned
// so the delete is retried instead of risking a deletion the namespace
// annotation would have prevented.
func (r *resourceReconciler) getDeletionPolicy(
	ctx context.Context,
	res acktypes.AWSResource,
) (ackv1alpha1.DeletionPolicy, error) {
	// look for deletion policy in CR metadata annotations
	resAnnotations := res.MetaObject().GetAnnotations()
	deletionPolicy, ok := resAnnotations[ackv1alpha1.AnnotationDeletionPolicy]
	if ok {
		return ackv1alpha1.DeletionPolicy(deletionPolicy), nil
	}

	// look for default deletion policy in namespace metadata annotations,
	// first in the namespace cache
	nsName := res.MetaObject().GetNamespace()
	serviceAlias := r.sc.GetMetadata().ServiceAlias
	if deletionPolicy, known := r.deletionPolicyNamespaces.LookupDeletionPolicy(nsName, serviceAlias); known {
		if deletionPolicy != "" {
			return ackv1alpha1.DeletionPolicy(deletionPolicy), nil
		}
		return r.cfg.DeletionPolicy, nil
	}

	// the cache does not know the namespace: read it from the API server
	ns := &corev1.Namespace{}
	err := r.apiReader.Get(ctx, client.ObjectKey{Name: nsName}, ns)
	switch {
	case apierrors.IsForbidden(err):
		ackrtlog.FromContext(ctx).Info(
			"not allowed to read the namespace; ignoring the namespace "+
				"deletion-policy annotation and using the --deletion-policy flag",
			"namespace", nsName,
			"deletion_policy", r.cfg.DeletionPolicy,
			"error", err.Error(),
		)
	case apierrors.IsNotFound(err):
		// The Namespace is gone, so there is no annotation to honour.
	case err != nil:
		return "", fmt.Errorf("reading namespace %q for its deletion policy: %w", nsName, err)
	default:
		key := serviceAlias + "." + ackv1alpha1.AnnotationDeletionPolicy
		if deletionPolicy, ok := ns.GetAnnotations()[key]; ok {
			return ackv1alpha1.DeletionPolicy(deletionPolicy), nil
		}
	}

	// use controller configuration policy
	return r.cfg.DeletionPolicy, nil
}

// getEndpointURL returns the endpoint URL for the supplied resource: the
// namespace's endpoint-url annotation if it is set, otherwise the endpoint URL
// in the controller configuration. It returns an error if the namespace's
// endpoint URL is invalid or unsafe.
func (r *resourceReconciler) getEndpointURL(
	res acktypes.AWSResource,
) (string, error) {

	// look for endpoint url in the namespace annotations
	namespace := res.MetaObject().GetNamespace()
	endpointURL, ok := r.carmCache.Namespaces.GetEndpointURL(namespace)
	if !ok {
		endpointURL, ok = r.irsCache.Namespaces.GetEndpointURL(namespace)
	}
	if ok {
		if err := r.cfg.ValidateEndpointURL(endpointURL); err != nil {
			return "", fmt.Errorf(
				"%s annotation on namespace %q: %v",
				ackv1alpha1.AnnotationEndpointURL, namespace, err,
			)
		}
		return endpointURL, nil
	}

	// use controller configuration EndpointURL, checked in Config.Validate
	return r.cfg.EndpointURL, nil
}

// getResyncPeriod returns the period of the recurring reconciler process which ensures the desired
// state of custom resources is maintained.
// It attempts to retrieve the duration from the following sources, in this order:
//  1. A resource-specific reconciliation resync period specified in the reconciliation resync
//     configuration map (--reconcile-default-resync-seconds).
//  2. A resource-specific requeue on success period specified by the resource manager factory.
//     The resource manager factory is controller-specific, and thus this period is to specified
//     by controller authors (using ack-generate).
//  3. The default reconciliation resync period period specified in the controller binary flags.
//     (--reconcile-resource-resync-seconds)
//  4. The default resync period defined in the ACK runtime package. Defined in defaultResyncPeriod
//     within the same file
//
// Each reconciler has a unique value to use. This function should only be called during the
// instantiation of an AWSResourceReconciler and should not be called during the reconciliation
// function r.Sync
func getResyncPeriod(rmf acktypes.AWSResourceManagerFactory, cfg ackcfg.Config) time.Duration {
	// The reconciliation resync period configuration has already been validated as
	// a clean map. Therefore, we can safely ignore any errors that may occur while
	// parsing it and avoid changing the signature of NewReconcilerWithClient.
	drc, _ := cfg.ParseReconcileResourceResyncSeconds()

	// First, try to use a resource-specific resync period if provided in the resource
	// resync period configuration.
	resourceKind := rmf.ResourceDescriptor().GroupVersionKind().Kind
	if duration, ok := drc[strings.ToLower(resourceKind)]; ok && duration > 0 {
		return time.Duration(duration) * time.Second
	}

	// Second, try to use a resource-specific requeue on success period specified by the
	// resource manager factory. This value is set during the code generation of the
	// controller and takes precedence over the default resync period period because
	// it allows existing controllers that rely on this value to maintain their intended
	// behavior.
	if duration := rmf.RequeueOnSuccessSeconds(); duration > 0 {
		return time.Duration(duration) * time.Second
	}

	// Third, try to use the default resync period resync period specified during controller
	// start-up.
	if cfg.ReconcileDefaultResyncSeconds > 0 {
		return time.Duration(cfg.ReconcileDefaultResyncSeconds) * time.Second
	}

	// If none of the above values are present or valid, use the default resync period
	// defined in the ACK runtime package. Defined in `defaultResyncPeriod` within the
	// same file
	return defaultResyncPeriod
}

// NewReconciler returns a new reconciler object
func NewReconciler(
	sc acktypes.ServiceController,
	rmf acktypes.AWSResourceManagerFactory,
	log logr.Logger,
	cfg ackcfg.Config,
	metrics *ackmetrics.Metrics,
	carmCache ackrtcache.Caches,
	irsCache *iamroleselector.Cache,
) acktypes.AWSResourceReconciler {
	return NewReconcilerWithClient(sc, nil, rmf, log, cfg, metrics, carmCache, irsCache)
}

// NewReconcilerWithClient returns a new reconciler object
// with Client(controller-runtime/pkg/client) already set.
func NewReconcilerWithClient(
	sc acktypes.ServiceController,
	kc client.Client,
	rmf acktypes.AWSResourceManagerFactory,
	log logr.Logger,
	cfg ackcfg.Config,
	metrics *ackmetrics.Metrics,
	carmCache ackrtcache.Caches,
	irsCache *iamroleselector.Cache,
) acktypes.AWSResourceReconciler {
	return newReconcilerWithClient(sc, kc, rmf, log, cfg, metrics, carmCache, irsCache, nil)
}

// newReconcilerWithClient is NewReconcilerWithClient with the namespace cache
// used for the namespace deletion-policy annotation. A nil cache makes
// getDeletionPolicy read the Namespace from the API server.
func newReconcilerWithClient(
	sc acktypes.ServiceController,
	kc client.Client,
	rmf acktypes.AWSResourceManagerFactory,
	log logr.Logger,
	cfg ackcfg.Config,
	metrics *ackmetrics.Metrics,
	carmCache ackrtcache.Caches,
	irsCache *iamroleselector.Cache,
	deletionPolicyNamespaces *ackrtcache.NamespaceCache,
) acktypes.AWSResourceReconciler {
	rtLog := log.WithName("ackrt")
	resyncPeriod := getResyncPeriod(rmf, cfg)
	rtLog.V(1).Info("Initiating reconciler",
		"reconciler kind", rmf.ResourceDescriptor().GroupVersionKind().Kind,
		"resync period seconds", resyncPeriod.Seconds(),
	)
	return &resourceReconciler{
		reconciler: reconciler{
			sc:        sc,
			kc:        kc,
			log:       rtLog,
			cfg:       cfg,
			metrics:   metrics,
			carmCache: carmCache,
			irsCache:  irsCache,

			deletionPolicyNamespaces: deletionPolicyNamespaces,
		},
		rmf:          rmf,
		rd:           rmf.ResourceDescriptor(),
		resyncPeriod: resyncPeriod,
	}
}
