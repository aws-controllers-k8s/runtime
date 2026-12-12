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
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// patchResourceMetadataAndSpec patches the CR's metadata and spec to latest's.
//
// The returned resource carries the new metadata.resourceVersion, so it can be
// patched again later in the reconcile with optimistic locking.
func (r *resourceReconciler) patchResourceMetadataAndSpec(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.patchResourceMetadataAndSpec")
	defer func() {
		exit(err)
	}()

	desiredCleaned := rm.ClearResolvedReferences(desired)
	latestCleaned := rm.ClearResolvedReferences(latest)

	// Keep controller-injected and aws:* tags out of the CR spec.
	rm.FilterSystemTags(desiredCleaned, r.cfg.ResourceTagKeys)
	rm.FilterSystemTags(latestCleaned, r.cfg.ResourceTagKeys)

	equalMetadata, err := ackcompare.MetaV1ObjectEqual(desiredCleaned.MetaObject(), latestCleaned.MetaObject())
	if err != nil {
		return latest, err
	}
	// filteredDelta hides differences on ignore-field-drift fields, which is
	// right for deciding whether to call Update but wrong here: on a write-back
	// such as late init, an ignored field may be the only difference, and the
	// value would be lost. So also patch when an ignored field differs between
	// base and target; steady-state drift stays a no-op since they agree.
	ignoredNeedsPersist := r.ignoredFieldNeedsPersist(desiredCleaned, latestCleaned)
	if equalMetadata && !ignoredNeedsPersist &&
		!r.filteredDelta(desiredCleaned, latestCleaned).DifferentAt("Spec") {
		rlog.Debug("no difference found between metadata and spec for desired and latest object.")
		return latest, nil
	}

	rlog.Enter("kc.Patch (metadata + spec)")
	lorig := latestCleaned.DeepCopy()
	patch := client.MergeFrom(desiredCleaned.RuntimeObject())

	err = patchMetadataAndSpec(ctx, r.kc, latestCleaned.RuntimeObject(), patch)

	if err == nil {
		if rlog.IsDebugEnabled() {
			js := getPatchDocument(patch, lorig.RuntimeObject())
			rlog.Debug("patched resource metadata + spec", "json", js)
		}
	}
	// Patch overwrote latest's status with desired's; restore it.
	latestCleaned.SetStatus(lorig)
	rlog.Exit("kc.Patch (metadata + spec)", err)
	return latestCleaned, err
}

// patchResourceStatus patches the CR's status to latest's without mutating either argument.
func (r *resourceReconciler) patchResourceStatus(
	ctx context.Context,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) error {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.patchResourceStatus")
	defer func() {
		exit(err)
	}()

	rlog.Enter("kc.Patch (status)")
	dobj := desired.DeepCopy().RuntimeObject()
	lobj := latest.DeepCopy().RuntimeObject()
	patch := client.MergeFrom(dobj)

	err = patchStatus(ctx, r.kc, r.apiReader, lobj, patch, rlog)

	if err == nil {
		if rlog.IsDebugEnabled() {
			js := getPatchDocument(patch, lobj)
			rlog.Debug("patched resource status", "json", js)
		}
	} else if apierrors.IsNotFound(err) {
		// A CR that is gone is not an error.
		err = nil
	}
	rlog.Exit("kc.Patch (status)", err)
	return err
}

// patchMarks applies each mark to res and patches the metadata it changed.
func (r *resourceReconciler) patchMarks(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
	marks ...func(acktypes.AWSResource),
) error {
	orig := r.rd.ResourceFromRuntimeObject(res.DeepCopy().RuntimeObject())
	for _, mark := range marks {
		mark(res)
	}
	_, err := r.patchResourceMetadataAndSpec(ctx, rm, orig, res)
	return err
}

// setResourceManaged adds the ACK finalizer to the CR.
func (r *resourceReconciler) setResourceManaged(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.setResourceManaged")
	defer func() {
		exit(err)
	}()

	if err = r.patchMarks(ctx, rm, res, r.rd.MarkManaged); err != nil {
		return err
	}
	rlog.Debug("marked resource as managed")
	return nil
}

// setResourceUnmanaged removes the ACK finalizer so the CR can be deleted.
func (r *resourceReconciler) setResourceUnmanaged(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) error {
	if !r.rd.IsManaged(res) {
		return nil
	}

	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.setResourceUnmanaged")
	defer func() {
		exit(err)
	}()

	if err = r.patchMarks(ctx, rm, res, r.rd.MarkUnmanaged); err != nil {
		return err
	}
	rlog.Debug("removed resource from management")
	return nil
}

// failOnResourceUnmanaged returns a terminal error if the CR has no ACK finalizer.
func (r *resourceReconciler) failOnResourceUnmanaged(
	ctx context.Context,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}

	ackcondition.SetTerminal(res, corev1.ConditionTrue, &ackcondition.NotManagedMessage, &ackcondition.NotManagedReason)
	return ackerr.Terminal
}

// getPatchDocument returns the patch as JSON, without managedFields, for debug logs.
func getPatchDocument(
	patch client.Patch,
	obj client.Object, // the diff of this will be represented in the patch
) string {
	js, _ := patch.Data(obj)
	var m map[string]interface{}
	_ = json.Unmarshal(js, &m)
	if md, ok := m["metadata"]; ok {
		if mv, ok := md.(map[string]interface{}); ok {
			delete(mv, "managedFields")
		}
	}
	js, _ = json.Marshal(m)
	return string(js)
}
