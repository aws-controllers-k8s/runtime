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
