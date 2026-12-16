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
	"github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// getPatchDocument returns a JSON string containing the object that will be
// patched in the Kubernetes API server.
//
// NOTE(jaypipes): Because the Kubernetes API server's server-side apply
// functionality introduces an enormous amount of verbose annotations in the
// resource metadata, and because those annotations are pretty unhelpful to
// ACK, we strip all that stuff out of the returned patch document.
func getPatchDocument(
	patch client.Patch,
	obj client.Object, // the diff of this will be represented in the patch
) string {
	js, _ := patch.Data(obj)
	var m map[string]interface{}
	_ = json.Unmarshal(js, &m)
	if md, ok := m["metadata"]; ok {
		// Strip out managedFields stuff, since it's super verbose and
		// doesn't offer any value to us (since we don't use server-side
		// apply
		if mv, ok := md.(map[string]interface{}); ok {
			if _, ok := mv["managedFields"]; ok {
				delete(mv, "managedFields")
			}
		}
	}
	js, _ = json.Marshal(m)
	return string(js)
}

// patchResourceMetadataAndSpec patches the custom resource in the Kubernetes
// API to match the supplied latest resource's metadata and spec.
//
// NOTE(redbackthomson): This method returns an updated version of the latest
// parameter. This version has an updated metadata.resourceVersion, which is
// incremented in the process of calling Patch. This is intentional, because
// without updating the resource's metadata.resourceVersion, the resource cannot
// be passed to Patch again later in the reconciliation if Patch is called with
// the Optimistic Locking option.
//
// See https://github.com/kubernetes-sigs/controller-runtime/blob/165a8c869c4388b861c7c91cb1e5330f6e07ee16/pkg/client/patch.go#L81-L84
// for more information.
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

	// Remove resolved references from the objects before patching
	desiredCleaned := rm.ClearResolvedReferences(desired)
	latestCleaned := rm.ClearResolvedReferences(latest)

	// Filter system tags from both sides before computing the patch.
	// This prevents controller-injected tags (services.k8s.aws/*) and
	// AWS-managed tags (aws:*) from being persisted to the CR spec.
	rm.FilterSystemTags(desiredCleaned, r.cfg.ResourceTagKeys)
	rm.FilterSystemTags(latestCleaned, r.cfg.ResourceTagKeys)

	equalMetadata, err := ackcompare.MetaV1ObjectEqual(desiredCleaned.MetaObject(), latestCleaned.MetaObject())
	if err != nil {
		return latest, err
	}
	// r.filteredDelta strips differences on ignore-field-drift fields. That
	// filtering is correct for the "should I call AWS Update?" and
	// requeue/synced decisions, but it is WRONG as the gate for skipping THIS
	// patch: on a write-back (e.g. late-init set spec.path="/"), the only
	// difference between the patch base (desiredCleaned) and the
	// to-be-persisted object (latestCleaned) may be on an ignored field. A
	// filtered delta reports "no difference", so we would skip the patch and
	// lose the late-initialized (and retained) value.
	//
	// To fix this without reintroducing drift churn, additionally treat the
	// resource as needing a patch when an ignored field's value actually differs
	// between the patch base and the to-be-persisted object (computed WITHOUT
	// the generated filter, via a direct unstructured per-path comparison). This
	// fires the patch exactly when a new value (e.g. from late-init) must be
	// persisted, and stays a no-op for steady-state ignored-field drift, where
	// the patch base and target already agree on the ignored field.
	//
	// Mock-safe: the unstructured comparison is only reached when the resource
	// carries the ignore-field-drift annotation, which in tests is always an
	// unstructured-backed resource (never the testify mocks, which carry no such
	// annotation and whose RuntimeObject cannot be converted to unstructured).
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
	// The call to Patch() above ends up setting the latest variable's Status
	// to the value of the desired variable's Status. We do not want this
	// behaviour; instead, we want to keep latest's original Status value.
	latestCleaned.SetStatus(lorig)
	rlog.Exit("kc.Patch (metadata + spec)", err)
	return latestCleaned, err
}

// patchResourceStatus patches the custom resource in the Kubernetes API to
// match the supplied latest resource.
//
// NOTE(jaypipes): We make a copy of both desired and latest parameters to
// avoid mutating either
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
		// reset the NotFound error so it is not printed in controller logs
		// providing false positive error
		err = nil
	}
	rlog.Exit("kc.Patch (status)", err)
	return err
}

// setResourceManaged marks the underlying CR in the supplied AWSResource with
// a finalizer that indicates the object is under ACK management and will not
// be deleted until that finalizer is removed (in setResourceUnmanaged())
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

	orig := res.DeepCopy().RuntimeObject()
	r.rd.MarkManaged(res)
	res, err = r.patchResourceMetadataAndSpec(ctx, rm, r.rd.ResourceFromRuntimeObject(orig), res)
	if err != nil {
		return err
	}
	rlog.Debug("marked resource as managed")
	return nil
}

// setResourceUnmanaged removes a finalizer from the underlying CR in the
// supplied AWSResource that indicates the object is under ACK management. This
// allows the CR to be deleted by the Kubernetes API server.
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

	orig := res.DeepCopy().RuntimeObject()
	r.rd.MarkUnmanaged(res)
	res, err = r.patchResourceMetadataAndSpec(ctx, rm, r.rd.ResourceFromRuntimeObject(orig), res)
	if err != nil {
		return err
	}
	rlog.Debug("removed resource from management")
	return nil
}

// failOnResourceUnmanaged ensures that the underlying CR in the supplied
// AWSResource has a finalizer. If it does not, it will set a Terminal condition
// and return with an error
func (r *resourceReconciler) failOnResourceUnmanaged(
	ctx context.Context,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}

	condition.SetTerminal(res, corev1.ConditionTrue, &condition.NotManagedMessage, &condition.NotManagedReason)
	return ackerr.Terminal
}
