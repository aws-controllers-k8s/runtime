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

	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// updateResource updates the AWS resource and patches the CR's metadata and spec.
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

	if err = r.failOnResourceUnmanaged(ctx, latest); err != nil {
		return latest, err
	}

	// Update gets a copy, never desired: a manager may return the object it was
	// given, and if that were desired, the base and target of the status merge
	// patch would be the same object and any status it set would be dropped.
	reconcileDesired := desired.DeepCopy()
	if r.cfg.FeatureGates.IsEnabled(featuregate.IgnoreFieldDrift) &&
		HasIgnoreFieldDrift(desired) {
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
	// Compare against what the service reports now, not the stored status.
	setStatusWithoutConditions(reconcileDesired, latest)

	delta := r.filteredDelta(reconcileDesired, latest)
	if delta.DifferentAt("Spec") {
		rlog.Info(
			"desired resource state has changed",
			"diff", delta.Differences,
		)
		rlog.Enter("rm.Update")
		updated, err = rm.Update(ctx, reconcileDesired, latest, delta)
		rlog.Exit("rm.Update", err, "latest", latest)
		updated, err = checkReturned("Update", updated, reconcileDesired, err)

		// `desired`, not `reconcileDesired`; before the error check. See ensureReferences.
		updated = r.ensureReferences(ctx, rm, desired, updated)

		if err != nil {
			return updated, err
		}
		// Write the declared values of ignored fields back; a failure is only logged.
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
