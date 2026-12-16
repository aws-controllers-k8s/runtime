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

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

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
