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

// lateInitializeResource late-initializes latest, patches the CR, and requeues while fields are still pending.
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
	lateInitializedLatest, err = checkReturned("LateInitialize", lateInitializedLatest, latest, err)
	// Patch even when a retry is pending; with no diff the patch is a no-op.
	if ackcompare.IsNotNil(lateInitializedLatest) {
		// The base is normally latest, which carries the declared spec, so the
		// patch holds what LateInitialize set. An ignore-field-drift field may
		// already be on latest, read from AWS, while the declared CR left it
		// unset; the diff would be empty and the value never stored. Rebase
		// those paths onto the declared desired so the patch carries them.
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
		if patchErr != nil {
			err = patchErr
		}
	}
	return lateInitializedLatest, err
}
