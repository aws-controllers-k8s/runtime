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
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlrtcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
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
	endpointURL := r.getEndpointURL(desired)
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
		if r.getDeletionPolicy(res) == ackv1alpha1.DeletionPolicyDelete &&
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
		},
		rmf:          rmf,
		rd:           rmf.ResourceDescriptor(),
		resyncPeriod: resyncPeriod,
	}
}
