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

	corev1 "k8s.io/api/core/v1"
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// failBeforeSync stops the reconciliation on err, a drift found before the
// resource is synced, and patches the resource's conditions to report it the
// way Sync reports an error it can recover from: ACK.Recoverable is True with
// the error, ACK.ResourceSynced is Unknown and Ready is False.
//
// err is returned, so the resource is requeued with a backoff and goes back
// to synced on its own once the drift is fixed. A drift is usually fixed
// outside of the spec, in the region annotation, the namespace's default
// region, CARM or an IAMRoleSelector, and none of these changes the
// resource's generation.
func (r *resourceReconciler) failBeforeSync(
	ctx context.Context,
	desired acktypes.AWSResource,
	selector *ackv1alpha1.IAMRoleSelector,
	err error,
) (ctrlrt.Result, error) {
	r.resetConditions(ctx, desired)
	latest := desired.DeepCopy()
	reason := err.Error()
	ackcondition.SetRecoverable(latest, corev1.ConditionTrue, &reason, nil)
	// There is no resource manager yet, and ensureConditions does not need
	// one when the reconciliation failed.
	r.ensureConditions(ctx, nil, latest, err)
	setIAMRoleSelectorCondition(latest, selector)
	return r.HandleReconcileError(ctx, desired, latest, err)
}

// regionDrifted returns the target region of the desired resource, and true
// if it is different from the region the resource exists in. Target region
// can be derived from the following places, in this order:
// 1) the region annotation on the resource
// 2) from the namespace annotation
// 3) the controller's region
func (r *resourceReconciler) regionDrifted(desired acktypes.AWSResource) (ackv1alpha1.AWSRegion, bool) {
	if desired.Identifiers() == nil || desired.Identifiers().Region() == nil {
		return "", false
	}

	currentRegion := desired.Identifiers().Region()

	// look for region in CR metadata annotations
	resAnnotations := desired.MetaObject().GetAnnotations()
	region, ok := resAnnotations[ackv1alpha1.AnnotationRegion]
	if ok {
		return ackv1alpha1.AWSRegion(region), ackv1alpha1.AWSRegion(region) != *currentRegion
	}

	// look for default region in namespace metadata annotations
	ns := desired.MetaObject().GetNamespace()
	nsRegion, ok := r.carmCache.Namespaces.GetDefaultRegion(ns)
	if !ok {
		nsRegion, ok = r.irsCache.Namespaces.GetDefaultRegion(ns)
	}
	if ok {
		return ackv1alpha1.AWSRegion(nsRegion), ackv1alpha1.AWSRegion(nsRegion) != *currentRegion
	}

	// use controller configuration region
	return ackv1alpha1.AWSRegion(r.cfg.Region), ackv1alpha1.AWSRegion(r.cfg.Region) != *currentRegion
}

// getRegion returns the region the resource exists in, or if the resource
// has yet to be created, the region the resource *should* be created in.
//
// If the resource has not yet been created, we look for the AWS region
// in the following order of precedence:
//   - The resource's `services.k8s.aws/region` annotation, if present
//   - The resource's Namespace's `services.k8s.aws/region` annotation, if present
//   - The controller's `--aws-region` CLI flag
func (r *resourceReconciler) getRegion(
	res acktypes.AWSResource,
) ackv1alpha1.AWSRegion {
	// first try to get the region from the status.resourceMetadata
	metadataRegion := res.Identifiers().Region()
	if metadataRegion != nil {
		return *metadataRegion
	}

	// look for region in CR metadata annotations
	resAnnotations := res.MetaObject().GetAnnotations()
	region, ok := resAnnotations[ackv1alpha1.AnnotationRegion]
	if ok {
		return ackv1alpha1.AWSRegion(region)
	}

	// look for default region in namespace metadata annotations
	ns := res.MetaObject().GetNamespace()
	defaultRegion, ok := r.carmCache.Namespaces.GetDefaultRegion(ns)
	if !ok {
		defaultRegion, ok = r.irsCache.Namespaces.GetDefaultRegion(ns)
	}
	if ok {
		return ackv1alpha1.AWSRegion(defaultRegion)
	}

	// use controller configuration region
	return ackv1alpha1.AWSRegion(r.cfg.Region)
}

// getEndpointURL returns the AWS account that owns the supplied resource.
// We look for the namespace associated endpoint url, if that is set we use it.
// Otherwise if none of these annotations are set we use the endpoint url specified
// in the configuration
func (r *resourceReconciler) getEndpointURL(
	res acktypes.AWSResource,
) string {

	// look for endpoint url in the namespace annotations
	namespace := res.MetaObject().GetNamespace()
	endpointURL, ok := r.carmCache.Namespaces.GetEndpointURL(namespace)
	if !ok {
		endpointURL, ok = r.irsCache.Namespaces.GetEndpointURL(namespace)
	}
	if ok {
		return endpointURL
	}

	// use controller configuration EndpointURL
	return r.cfg.EndpointURL
}
