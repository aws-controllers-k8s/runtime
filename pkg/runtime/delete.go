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

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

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

// getDeletionPolicy returns the resource's deletion policy based on the default
// behaviour or any other overriding annotations.
//
// We look for the deletion policy in the annotations based on the following
// precedence:
//   - The resource's `services.k8s.aws/deletion-policy` annotation, if present
//   - The resource's Namespace's `{service}.services.k8s.aws/deletion-policy` annotation, if present
//   - The controller's `--deletion-policy` CLI flag
func (r *resourceReconciler) getDeletionPolicy(
	res acktypes.AWSResource,
) ackv1alpha1.DeletionPolicy {
	// look for deletion policy in CR metadata annotations
	resAnnotations := res.MetaObject().GetAnnotations()
	deletionPolicy, ok := resAnnotations[ackv1alpha1.AnnotationDeletionPolicy]
	if ok {
		return ackv1alpha1.DeletionPolicy(deletionPolicy)
	}

	// look for default deletion policy in namespace metadata annotations
	ns := res.MetaObject().GetNamespace()
	deletionPolicy, ok = r.carmCache.Namespaces.GetDeletionPolicy(ns, r.sc.GetMetadata().ServiceAlias)
	if !ok {
		deletionPolicy, ok = r.irsCache.Namespaces.GetDeletionPolicy(ns, r.sc.GetMetadata().ServiceAlias)
	}
	if ok {
		return ackv1alpha1.DeletionPolicy(deletionPolicy)
	}

	// use controller configuration policy
	return r.cfg.DeletionPolicy
}
