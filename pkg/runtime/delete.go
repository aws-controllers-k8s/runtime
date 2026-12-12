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
	"time"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// deleteTerminalRequeueDelay spaces the retries of a delete that failed terminally.
const deleteTerminalRequeueDelay = 5 * time.Minute

// reconcileDeletion deletes the AWS resource, or only releases the CR when it is retained or read-only.
func (r *resourceReconciler) reconcileDeletion(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	if !r.rd.IsManaged(res) {
		return res, nil
	}
	if r.deletesInAWS(res) {
		r.resetConditions(ctx, res)
		// Resolve references before deleting; errors are ignored.
		resolved, _, _ := rm.ResolveReferences(ctx, r.apiReader, res)
		latest, err := r.deleteResource(ctx, rm, resolved)
		if err == nil {
			return latest, nil
		}
		r.ensureConditions(ctx, rm, latest, err)
		// A terminal delete error is often fixed outside the spec, such as
		// deletion protection turned off in AWS, so keep retrying slowly.
		if err == ackerr.Terminal {
			err = requeue.NeededAfter(err, deleteTerminalRequeueDelay)
		}
		return latest, err
	}

	ackrtlog.FromContext(ctx).Info("AWS resource will not be deleted - deletion policy set to retain")
	if err := r.setResourceUnmanaged(ctx, rm, res); err != nil {
		return res, err
	}
	return r.handleRequeues(ctx, res)
}

// preDeleteSync applies spec changes such as DeletionProtectionEnabled before Delete.
func (r *resourceReconciler) preDeleteSync(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	observed acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	rlog := ackrtlog.FromContext(ctx)
	rlog.Enter("r.preDeleteSync")
	defer rlog.Exit("r.preDeleteSync", nil)

	// Only descriptors with DeltaForPreDelete see the is_ignored fields that matter here.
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

	// merged is observed with only the differing fields taken from desired.
	updated, err := rm.Update(ctx, merged, observed, delta)
	updated, err = checkReturned("Update", updated, observed, err)
	if err != nil {
		return observed, err
	}
	return updated, nil
}

// deleteResource deletes the AWS resource and releases the CR once it is gone.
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
	observed, err = checkReturned("ReadOne", observed, current, err)
	if err != nil {
		if err == ackerr.NotFound {
			return current, r.setResourceUnmanaged(ctx, rm, current)
		}
		if ackcompare.IsNotNil(observed) {
			return observed, err
		}
		return ackcondition.WithRecoverableCondition(current, err), err
	}
	observed, err = r.preDeleteSync(ctx, rm, current, observed)
	if err != nil {
		return observed, err
	}

	// Delete may change its input in place (CloudFront's Distribution does); diff against a copy.
	beforeDelete := observed.DeepCopy()
	rlog.Enter("rm.Delete")
	latest, err := rm.Delete(ctx, observed)
	rlog.Exit("rm.Delete", err)
	if ackcompare.IsNotNil(latest) {
		// Save what Delete changed in the spec or metadata, for an
		// asynchronous delete. The base is beforeDelete so the patch holds only
		// Delete's changes: a failing Delete returns the resource read from
		// AWS, and diffing against current would write that over the user's
		// spec. HandleReconcileError saves the status.
		latest, _ = r.patchResourceMetadataAndSpec(ctx, rm, beforeDelete, latest)
	}
	if err != nil {
		// An asynchronous Delete should return a RequeueNeededAfter.
		if ackcompare.IsNil(latest) {
			latest = ackcondition.WithRecoverableCondition(beforeDelete, err)
		}
		return latest, err
	}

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

// getDeletionPolicy returns the first of: the CR's deletion-policy annotation,
// its namespace's {service}.services.k8s.aws/deletion-policy annotation, the
// controller's --deletion-policy.
func (r *resourceReconciler) getDeletionPolicy(
	res acktypes.AWSResource,
) ackv1alpha1.DeletionPolicy {
	resAnnotations := res.MetaObject().GetAnnotations()
	deletionPolicy, ok := resAnnotations[ackv1alpha1.AnnotationDeletionPolicy]
	if ok {
		return ackv1alpha1.DeletionPolicy(deletionPolicy)
	}

	ns := res.MetaObject().GetNamespace()
	service := r.sc.GetMetadata().ServiceAlias
	if deletionPolicy, ok = r.namespaceValue(func(c *ackrtcache.NamespaceCache) (string, bool) {
		return c.GetDeletionPolicy(ns, service)
	}); ok {
		return ackv1alpha1.DeletionPolicy(deletionPolicy)
	}

	return r.cfg.DeletionPolicy
}

// deletesInAWS returns true if deleting res deletes its AWS resource, rather
// than only releasing the CR.
func (r *resourceReconciler) deletesInAWS(res acktypes.AWSResource) bool {
	readOnly := r.cfg.FeatureGates.IsEnabled(featuregate.ReadOnlyResources) && IsReadOnly(res)
	return r.getDeletionPolicy(res) == ackv1alpha1.DeletionPolicyDelete && !readOnly
}

// callsAWS returns false for a CR whose reconcile only releases it.
func (r *resourceReconciler) callsAWS(res acktypes.AWSResource) bool {
	return !res.IsBeingDeleted() || (r.rd.IsManaged(res) && r.deletesInAWS(res))
}
