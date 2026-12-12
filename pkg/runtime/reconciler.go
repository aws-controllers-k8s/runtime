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
	"maps"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlrtcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	"github.com/aws-controllers-k8s/runtime/pkg/runtime/iamroleselector"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

const (
	// defaultResyncPeriod is the resync period when nothing configures one.
	defaultResyncPeriod = 10 * time.Hour
	// roleARNNotAvailableRequeueDelay is the requeue delay while no role ARN is available.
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

// resourceReconciler reconciles the CRs of one kind.
type resourceReconciler struct {
	reconciler
	rmf          acktypes.AWSResourceManagerFactory
	rd           acktypes.AWSResourceDescriptor
	resyncPeriod time.Duration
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

// NewReconcilerWithClient returns a new reconciler with kc and apiReader set.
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

// GroupVersionKind returns the GVK reconciled by this reconciler.
func (r *resourceReconciler) GroupVersionKind() *schema.GroupVersionKind {
	if r.rd == nil {
		return nil
	}
	gvk := r.rd.GroupVersionKind()
	return &gvk
}

// BindControllerManager registers the reconciler with mgr.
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
		eventFilter(),
	).WithOptions(
		ctrlrtcontroller.Options{
			MaxConcurrentReconciles: maxConcurrentReconciles,
		},
	).Complete(r)
}

// Reconcile implements controller-runtime's Reconciler.
func (r *resourceReconciler) Reconcile(ctx context.Context, req ctrlrt.Request) (ctrlrt.Result, error) {
	// Let an in-flight reconcile finish its AWS calls during shutdown.
	ctx, cancel := withShutdownGrace(ctx, shutdownGracePeriod)
	defer cancel()

	desired, err := r.getAWSResource(ctx, req)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The CR is gone.
			return ctrlrt.Result{}, nil
		}
		return ctrlrt.Result{}, err
	}

	rlog := ackrtlog.NewResourceLogger(
		r.log, desired,
		"kind", r.rd.GroupVersionKind().Kind,
		"namespace", req.Namespace,
		"name", req.Name,
	)
	ctx = context.WithValue(ctx, ackrtlog.ContextKey, rlog)
	ctx = context.WithValue(ctx, "resourceNamespace", req.Namespace)

	t, err := r.resolveTarget(ctx, desired)
	var wait *waitForCache
	var unavailable *roleUnavailable
	switch {
	case errors.As(err, &wait):
		rlog.Info(wait.Error() + ", requeueing")
		return ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, nil
	case errors.As(err, &unavailable):
		return r.handleCacheError(ctx, unavailable.err, desired)
	case err != nil:
		return r.failBeforeSync(ctx, desired, t.selector, err)
	}
	if err := r.driftError(ctx, desired, t.region, t.account); err != nil {
		return r.failBeforeSync(ctx, desired, t.selector, err)
	}

	rm, err := r.resourceManagerFor(ctx, desired, t.account, t.region, t.roleARN)
	if err != nil {
		return ctrlrt.Result{}, err
	}
	latest, err := r.reconcile(ctx, rm, desired)
	if latest != nil {
		setIAMRoleSelectorCondition(latest, t.selector)
	}
	return r.HandleReconcileError(ctx, desired, latest, err)
}

// HandleReconcileError patches latest's status, if set, and maps err to a result.
func (r *resourceReconciler) HandleReconcileError(
	ctx context.Context,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
	err error,
) (ctrlrt.Result, error) {
	if ackcompare.IsNotNil(latest) {
		// Patched even for an unmanaged CR, so a reference error is reported.
		patchErr := r.patchResourceStatus(ctx, desired, latest)
		// Without a requeue the status would wait for the next resync; retry instead.
		if patchErr != nil && (err == nil || err == ackerr.Terminal) {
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

// reconcile deletes or syncs res and returns the latest observed state.
func (r *resourceReconciler) reconcile(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	if res.IsBeingDeleted() {
		return r.reconcileDeletion(ctx, rm, res)
	}
	latest, err := r.Sync(ctx, rm, res)
	if err != nil {
		return latest, err
	}
	return r.handleRequeues(ctx, latest)
}

// getAWSResource reads the CR from the API server. It is called once per
// reconcile; mind the API server rate limit before calling it more often.
func (r *resourceReconciler) getAWSResource(
	ctx context.Context,
	req ctrlrt.Request,
) (acktypes.AWSResource, error) {
	ro := r.rd.EmptyRuntimeObject()
	// Read uncached: the cached client can return a stale copy, and one read
	// per reconcile is cheap enough. See
	// https://github.com/aws-controllers-k8s/community/issues/894
	if err := r.apiReader.Get(ctx, req.NamespacedName, ro); err != nil {
		return nil, err
	}
	if ro != nil && ro.GetObjectKind() != nil {
		ro.GetObjectKind().SetGroupVersionKind(r.rd.GroupVersionKind())
	}
	return r.rd.ResourceFromRuntimeObject(ro), nil
}

// handleRequeues requeues after the resync period when synced, else after the default delay.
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
			if condition.Status == corev1.ConditionTrue {
				rlog.Debug("requeuing", "after", r.resyncPeriod)
				return latest, requeue.NeededAfter(nil, r.resyncPeriod)
			}
			rlog.Debug(
				"requeueing resource after finding resource synced condition false",
			)
			return latest, requeue.NeededAfter(
				ackerr.TemporaryOutOfSync, requeue.DefaultRequeueAfterDuration)
		}
	}
	return latest, nil
}

// eventFilter triggers a reconcile on a generation change or a change to any ACK annotation.
func eventFilter() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				if e.ObjectOld == nil || e.ObjectNew == nil {
					return false
				}
				return !maps.Equal(
					ackAnnotations(e.ObjectOld.GetAnnotations()),
					ackAnnotations(e.ObjectNew.GetAnnotations()),
				)
			},
		},
	)
}

// ackAnnotations returns the annotations whose key has the ACK prefix.
func ackAnnotations(annotations map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range annotations {
		if strings.HasPrefix(k, ackv1alpha1.AnnotationPrefix) {
			out[k] = v
		}
	}
	return out
}

// getResyncPeriod returns the resync period, from the first of:
//  1. the kind's entry in --reconcile-resource-resync-seconds
//  2. the factory's RequeueOnSuccessSeconds, set by ack-generate; it wins
//     over the default so existing controllers keep their behaviour
//  3. --reconcile-default-resync-seconds
//  4. defaultResyncPeriod
//
// It is called once, when the reconciler is created.
func getResyncPeriod(rmf acktypes.AWSResourceManagerFactory, cfg ackcfg.Config) time.Duration {
	// Already validated at startup.
	drc, _ := cfg.ParseReconcileResourceResyncSeconds()

	resourceKind := rmf.ResourceDescriptor().GroupVersionKind().Kind
	if duration, ok := drc[strings.ToLower(resourceKind)]; ok && duration > 0 {
		return time.Duration(duration) * time.Second
	}

	if duration := rmf.RequeueOnSuccessSeconds(); duration > 0 {
		return time.Duration(duration) * time.Second
	}

	if cfg.ReconcileDefaultResyncSeconds > 0 {
		return time.Duration(cfg.ReconcileDefaultResyncSeconds) * time.Second
	}

	return defaultResyncPeriod
}
