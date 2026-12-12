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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// syncMode holds the per-reconcile flags that pick Sync's path.
type syncMode struct {
	isAdopted      bool
	adoptionPolicy AdoptionPolicy // empty unless on the adoption path
	isReadOnly     bool
}

// Sync makes the AWS resource match desired and returns the latest observed state.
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

	// Error paths set latest so the deferred ensureConditions reports Synced and Ready.
	mode, err := r.syncModeFor(ctx, desired)
	if err != nil {
		latest = ackcondition.WithTerminalCondition(desired, err)
		err = ackerr.Terminal
		return latest, err
	}

	resolved, err := r.resolveDesired(ctx, rm, desired, mode)
	if err != nil {
		latest = resolved
		return latest, err
	}

	latest, done, err := r.syncObserved(ctx, rm, desired, resolved, mode)
	if done {
		return latest, err
	}

	// `resolved` is the declared base, so late-initialized ignore-field-drift fields persist.
	latest, err = r.lateInitializeResource(ctx, rm, resolved, latest)
	return latest, err
}

// syncModeFor reads desired's adoption and read-only settings; an error is terminal.
func (r *resourceReconciler) syncModeFor(
	ctx context.Context,
	desired acktypes.AWSResource,
) (syncMode, error) {
	rlog := ackrtlog.FromContext(ctx)
	mode := syncMode{isAdopted: IsAdopted(desired)}
	rlog.WithValues("is_adopted", mode.isAdopted)

	var err error
	if mode.adoptionPolicy, err = r.adoptionPolicyFor(desired); err != nil {
		return mode, err
	}

	mode.isReadOnly = IsReadOnly(desired) && r.cfg.FeatureGates.IsEnabled(featuregate.ReadOnlyResources)
	if mode.isReadOnly {
		rlog.WithValues("is_read_only", mode.isReadOnly)
	}

	// A malformed ignore-field-drift path leaves the user's intent unclear, and
	// reconciling could touch a field they meant to ignore, so it is terminal.
	// It is not requeued: only an annotation change can fix it, and an ACK
	// annotation change triggers a reconcile (see eventFilter).
	if r.cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) &&
		HasIgnoreFieldDrift(desired) {
		if bad := malformedIgnorePaths(desired); len(bad) > 0 {
			return mode, fmt.Errorf(
				"ignore-field-drift annotation contains malformed paths %v; "+
					"fix the annotation before reconciliation can proceed", bad,
			)
		}
	}
	return mode, nil
}

// resolveDesired resolves references, applies adoption fields and ensures tags.
func (r *resourceReconciler) resolveDesired(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	mode syncMode,
) (acktypes.AWSResource, error) {
	rlog := ackrtlog.FromContext(ctx)
	rlog.Enter("rm.ResolveReferences")
	resolved, hasReferences, err := rm.ResolveReferences(ctx, r.apiReader, desired)
	rlog.Exit("rm.ResolveReferences", err)
	// Only adopt and read-only CRs go on without their references.
	if err != nil && mode.adoptionPolicy != AdoptionPolicy_Adopt && !mode.isReadOnly {
		return ackcondition.WithReferencesResolvedCondition(desired, err), err
	}
	if hasReferences {
		resolved = ackcondition.WithReferencesResolvedCondition(resolved, err)
	}

	if mode.adoptionPolicy != "" {
		if resolved, err = r.applyAdoptionFields(ctx, desired, resolved, mode.adoptionPolicy); err != nil {
			return ackcondition.WithTerminalCondition(desired, err), ackerr.Terminal
		}
	}

	if !mode.isReadOnly {
		rlog.Enter("rm.EnsureTags")
		err = rm.EnsureTags(ctx, resolved, r.sc.GetMetadata())
		rlog.Exit("rm.EnsureTags", err)
		if err != nil {
			// A copy, since resolved may be the status patch base itself.
			return ackcondition.WithRecoverableCondition(resolved, err), err
		}
	}
	return resolved, nil
}

// syncObserved reads the resource and creates, adopts or updates it; done skips late init.
func (r *resourceReconciler) syncObserved(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	resolved acktypes.AWSResource,
	mode syncMode,
) (latest acktypes.AWSResource, done bool, err error) {
	rlog := ackrtlog.FromContext(ctx)
	rlog.Enter("rm.ReadOne")
	latest, err = rm.ReadOne(ctx, resolved)
	rlog.Exit("rm.ReadOne", err)
	latest, err = checkReturned("ReadOne", latest, resolved, err)
	if err == ackerr.NotFound {
		return r.syncNotFound(ctx, rm, desired, resolved, mode)
	}
	if err != nil {
		if ackcompare.IsNil(latest) {
			latest = ackcondition.WithRecoverableCondition(resolved, err)
		}
		return latest, true, err
	}
	return r.syncFound(ctx, rm, desired, resolved, latest, mode)
}

// syncNotFound creates the resource, unless the CR only adopts or reads it.
func (r *resourceReconciler) syncNotFound(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	resolved acktypes.AWSResource,
	mode syncMode,
) (acktypes.AWSResource, bool, error) {
	// The controller does not create a resource that the CR adopts or only
	// reads. Without a status patch the CR keeps the conditions an earlier
	// reconcile wrote, and those can say the resource is synced, so return a
	// resource with a Recoverable condition for HandleReconcileError to patch.
	if mode.adoptionPolicy == AdoptionPolicy_Adopt || mode.isAdopted {
		return adoptedResourceNotFound(resolved)
	}
	if mode.isReadOnly {
		err := ackerr.ReadOnlyResourceNotFound
		return ackcondition.WithRecoverableCondition(resolved, err), true, requeue.NeededAfter(err, requeue.DefaultRequeueAfterDuration)
	}
	created, err := r.createResource(ctx, rm, resolved, desired)
	return created, err != nil, err
}

// syncFound adopts, reports on or updates the resource that ReadOne found.
func (r *resourceReconciler) syncFound(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	resolved acktypes.AWSResource,
	latest acktypes.AWSResource,
	mode syncMode,
) (acktypes.AWSResource, bool, error) {
	switch {
	case mode.adoptionPolicy == AdoptionPolicy_Adopt:
		return r.adoptResource(ctx, rm, desired, latest)
	case mode.isReadOnly:
		delta := r.filteredDelta(desired, latest)
		if delta.DifferentAt("Spec") {
			ackrtlog.FromContext(ctx).Info(
				"desired resource state has changed, but resource is read-only - skipping update",
				"skipped", true,
				"diff", delta.Differences,
			)
		}
		return latest, true, nil
	case mode.adoptionPolicy == AdoptionPolicy_AdoptOrCreate:
		return r.adoptExistingResource(ctx, rm, desired, latest)
	default:
		updated, err := r.updateResource(ctx, rm, resolved, latest)
		return updated, err != nil, err
	}
}

// resetConditions clears the conditions so they reflect only this reconcile.
func (r *resourceReconciler) resetConditions(
	ctx context.Context,
	res acktypes.AWSResource,
) {
	defer ackrtlog.FromContext(ctx).Trace("r.resetConditions")(nil)
	ackcondition.Clear(res)
}

// ensureConditions sets ACK.ResourceSynced if nothing else did; rm may be nil when reconcileErr is set.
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
			// Terminal keeps the default False/NotSynced; any other error leaves sync Unknown.
			if reconcileErr != ackerr.Terminal {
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

// ensureReferences restores onto latest the *Ref fields that Create or Update
// dropped, taking them from desired; see acktypes.ReferenceEnsurer.
//
// The source is desired, never the copy handed to the manager, because a
// manager may mutate what it is given (apigateway's ApiKey sdkUpdate does).
// It runs before the error is inspected, because a manager may return a
// resource alongside a requeue error and that object reaches the caller.
//
// Not called on adopt (the spec is replaced), late init (its base carries no
// references) or delete (the CR is about to go).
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
		rlog.Debug("resource manager does not implement ReferenceEnsurer; " +
			"skipping reference restoration")
		return latest
	}
	rlog.Enter("rm.EnsureReferences")
	out := e.EnsureReferences(desired, latest)
	rlog.Exit("rm.EnsureReferences", nil)
	return out
}

// setStatusWithoutConditions copies a deep copy of src's status onto dst,
// keeping dst's conditions.
//
// SetStatus replaces the whole status, conditions included. Taking src's
// conditions would stop ensureConditions from recomputing them (it runs only
// while Synced is nil); dropping dst's would lose those set after
// resetConditions, notably ACK.ReferencesResolved.
func setStatusWithoutConditions(dst, src acktypes.AWSResource) {
	conditions := dst.Conditions()
	dst.SetStatus(src.DeepCopy())
	dst.ReplaceConditions(conditions)
}

// checkReturned reports a manager call that returned no resource and no
// error on a copy of fallback, since everything after the call needs one.
func checkReturned(op string, res, fallback acktypes.AWSResource, err error) (acktypes.AWSResource, error) {
	if err != nil || ackcompare.IsNotNil(res) {
		return res, err
	}
	err = fmt.Errorf("resource manager %s returned no resource and no error", op)
	return ackcondition.WithRecoverableCondition(fallback, err), err
}
