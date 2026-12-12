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
	"fmt"
	"strings"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// AdoptionPolicy is the value of the adoption-policy annotation.
type AdoptionPolicy string

const (
	// AdoptionPolicy_Adopt adopts an existing resource and never creates one.
	AdoptionPolicy_Adopt AdoptionPolicy = "adopt"
	// AdoptionPolicy_AdoptOrCreate adopts the resource if it exists, else creates it.
	AdoptionPolicy_AdoptOrCreate AdoptionPolicy = "adopt-or-create"
)

// IsAdopted returns true if the CR has the adopted annotation set to true.
func IsAdopted(res acktypes.AWSResource) bool {
	mo := res.MetaObject()
	if mo == nil {
		panic("IsAdopted received resource with nil RuntimeObject")
	}
	for k, v := range mo.GetAnnotations() {
		if k == ackv1alpha1.AnnotationAdopted {
			return strings.ToLower(v) == "true"
		}
	}
	return false
}

// GetAdoptionPolicy returns the adoption-policy annotation; an unknown value is an error.
func GetAdoptionPolicy(res acktypes.AWSResource) (AdoptionPolicy, error) {
	mo := res.MetaObject()
	if mo == nil {
		panic("getAdoptionPolicy received resource with nil RuntimeObject")
	}
	policy, ok := mo.GetAnnotations()[ackv1alpha1.AnnotationAdoptionPolicy]
	if !ok {
		return "", nil
	}

	if policy != string(AdoptionPolicy_Adopt) && policy != string(AdoptionPolicy_AdoptOrCreate) {
		return "", fmt.Errorf("unrecognized adoption policy %s. Supported policies are \"%s\" and \"%s\"", policy, AdoptionPolicy_Adopt, AdoptionPolicy_AdoptOrCreate)
	}

	return AdoptionPolicy(policy), nil
}

// NeedAdoption returns true if the CR has an adoption policy and is not yet adopted.
func NeedAdoption(res acktypes.AWSResource) bool {
	adoptionPolicy, _ := GetAdoptionPolicy(res)
	return adoptionPolicy != "" && !IsAdopted(res)
}

// ExtractAdoptionFields parses the adoption-fields annotation.
func ExtractAdoptionFields(res acktypes.AWSResource) (map[string]string, error) {
	fields := getAdoptionFields(res)
	if fields == "" {
		return nil, fmt.Errorf(
			"services.k8s.aws/adoption-fields annotation is required when " +
				"adoption-policy is set to 'adopt'; please provide the resource " +
				"identifier fields as a JSON object (e.g. '{\"name\": \"my-resource\"}')",
		)
	}

	extractedFields := &map[string]string{}
	err := json.Unmarshal([]byte(fields), extractedFields)
	if err != nil {
		return nil, fmt.Errorf("failed to parse services.k8s.aws/adoption-fields annotation as JSON: %w", err)
	}

	return *extractedFields, nil
}

// adoptionPolicyFor returns desired's adoption policy, or "" when the CR is not on the adoption path.
func (r *resourceReconciler) adoptionPolicyFor(desired acktypes.AWSResource) (AdoptionPolicy, error) {
	policy, err := GetAdoptionPolicy(desired)
	if err != nil {
		return "", err
	}
	if !NeedAdoption(desired) || r.rd.IsManaged(desired) ||
		!r.cfg.FeatureGates.IsEnabled(featuregate.ResourceAdoption) {
		return "", nil
	}
	return policy, nil
}

// applyAdoptionFields returns the resource to read for adoption.
func (r *resourceReconciler) applyAdoptionFields(
	ctx context.Context,
	desired acktypes.AWSResource,
	resolved acktypes.AWSResource,
	policy AdoptionPolicy,
) (acktypes.AWSResource, error) {
	populated, err := r.populateFromAdoptionFields(ctx, desired, policy)
	if err != nil {
		return nil, err
	}
	if policy != AdoptionPolicy_AdoptOrCreate {
		return populated, nil
	}
	resolved = resolved.DeepCopy()
	resolved.SetStatus(populated)
	return resolved, nil
}

// populateFromAdoptionFields returns a copy of desired with the adoption-fields annotation applied.
func (r *resourceReconciler) populateFromAdoptionFields(
	ctx context.Context,
	desired acktypes.AWSResource,
	adoptionPolicy AdoptionPolicy,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.populateFromAdoptionFields")
	defer func() {
		exit(err)
	}()
	rlog.Debug("Populating Resource")
	adoptionFields, err := ExtractAdoptionFields(desired)
	if err != nil {
		// adopt-or-create may name its identifiers in the spec.
		if adoptionPolicy == AdoptionPolicy_AdoptOrCreate {
			return desired, nil
		}
		return desired, ackerr.NewTerminalError(err)
	}

	populated := desired.DeepCopy()
	err = populated.PopulateResourceFromAnnotation(adoptionFields)
	// TODO (michaelhtm) change PopulateResourceFromAnnotation to understand
	// adopt-or-create, and validate Spec fields are not nil...
	if err != nil && adoptionPolicy != AdoptionPolicy_AdoptOrCreate {
		return nil, fmt.Errorf("populating adoption fields: %w", err)
	}

	return populated, nil
}

// setResourceManagedAndAdopted adds the finalizer and adopted annotation.
//
// The status is patched first: the two writes cannot be atomic, and a failure
// between them leaves the CR unadopted, so the next reconcile retries. The
// reverse order can store adopted=true with an empty status, which is never
// recovered since NeedAdoption is then false.
func (r *resourceReconciler) setResourceManagedAndAdopted(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.setResourceManagedAndAdopted")
	defer func() {
		exit(err)
	}()

	if err = r.patchResourceStatus(ctx, desired, res); err != nil {
		return err
	}

	if err = r.patchMarks(ctx, rm, res, r.rd.MarkManaged, r.rd.MarkAdopted); err != nil {
		return err
	}
	rlog.Debug("marked resource as managed and adopted")
	return nil
}

// adoptResource manages the found resource and replaces the CR's spec, references included, with it.
func (r *resourceReconciler) adoptResource(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) (acktypes.AWSResource, bool, error) {
	rm.FilterSystemTags(latest, r.cfg.ResourceTagKeys)
	if err := r.setResourceManagedAndAdopted(ctx, rm, desired, latest); err != nil {
		return latest, true, err
	}
	adopted, err := r.patchResourceMetadataAndSpec(ctx, rm, desired, latest)
	return adopted, err != nil, err
}

// adoptExistingResource manages a found adopt-or-create resource and requeues to update it.
func (r *resourceReconciler) adoptExistingResource(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	latest acktypes.AWSResource,
) (acktypes.AWSResource, bool, error) {
	if err := r.setResourceManagedAndAdopted(ctx, rm, desired, latest); err != nil {
		return latest, true, err
	}
	return latest, true, requeue.NeededAfter(fmt.Errorf("adopted resource, requeuing to check for updates"), requeue.DefaultRequeueAfterDuration)
}

func getAdoptionFields(res acktypes.AWSResource) string {
	mo := res.MetaObject()
	if mo == nil {
		panic("ExtractRequiredFields received resource with nil RuntimeObject")
	}

	for k, v := range mo.GetAnnotations() {
		if k == ackv1alpha1.AnnotationAdoptionFields {
			return v
		}
	}
	return ""
}

// adoptedResourceNotFound stops a reconcile whose adopted resource is gone.
func adoptedResourceNotFound(resolved acktypes.AWSResource) (acktypes.AWSResource, bool, error) {
	err := ackerr.AdoptedResourceNotFound
	return ackcondition.WithRecoverableCondition(resolved, err), true, requeue.NeededAfter(err, requeue.DefaultRequeueAfterDuration)
}
