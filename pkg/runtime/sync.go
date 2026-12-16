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
