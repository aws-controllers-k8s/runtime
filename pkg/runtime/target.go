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
	"fmt"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// resourceManagerFor returns a resource manager for region, assuming roleARN if it is set.
func (r *resourceReconciler) resourceManagerFor(
	ctx context.Context,
	desired acktypes.AWSResource,
	acctID ackv1alpha1.AWSAccountID,
	region ackv1alpha1.AWSRegion,
	roleARN ackv1alpha1.AWSResourceName,
) (acktypes.AWSResourceManager, error) {
	endpointURL := r.getEndpointURL(desired)
	clientConfig, err := r.sc.NewAWSConfig(
		ctx, region, &endpointURL, roleARN, r.rd.GroupVersionKind(), desired.MetaObject().GetLabels(),
	)
	if err != nil {
		return nil, err
	}
	ackrtlog.FromContext(ctx).WithValues(
		"account", acctID,
		"role", roleARN,
		"region", region,
	)
	return r.rmf.ManagerFor(
		r.cfg, clientConfig, r.log, r.metrics, r, acctID, region, roleARN,
	)
}

// driftError returns an error if desired exists in a region or account other than its target.
func (r *resourceReconciler) driftError(
	ctx context.Context,
	desired acktypes.AWSResource,
	region ackv1alpha1.AWSRegion,
	acctID ackv1alpha1.AWSAccountID,
) error {
	rlog := ackrtlog.FromContext(ctx)
	// A resource being deleted is deleted where it is.
	if desiredRegion, drifted := r.regionDrifted(desired); drifted && !desired.IsBeingDeleted() {
		msg := fmt.Sprintf(
			"Resource already exists in region %s, but the desired state specifies region %s. ",
			region, desiredRegion,
		)
		rlog.Info(
			msg,
			"current_region", region,
			"desired_region", desiredRegion,
		)
		return errors.New(msg)
	}
	ids := desired.Identifiers()
	if ids != nil && ids.OwnerAccountID() != nil && *ids.OwnerAccountID() != acctID {
		msg := fmt.Sprintf(
			"Resource already exists in account %s, but the role used for reconciliation is in account %s. ",
			*ids.OwnerAccountID(), acctID,
		)
		rlog.Info(
			msg,
			"current_account", *ids.OwnerAccountID(),
			"desired_account", acctID,
		)
		return errors.New(msg)
	}
	return nil
}

// regionDrifted returns the target region and whether it differs from the resource's region.
func (r *resourceReconciler) regionDrifted(desired acktypes.AWSResource) (ackv1alpha1.AWSRegion, bool) {
	if desired.Identifiers() == nil || desired.Identifiers().Region() == nil {
		return "", false
	}
	target := r.targetRegion(desired)
	return target, target != *desired.Identifiers().Region()
}

// failBeforeSync reports a drift found before Sync the way Sync reports a
// recoverable error, and returns err so the resource is requeued.
//
// A drift is usually fixed outside the spec, in the region annotation, the
// namespace's default region, CARM or an IAMRoleSelector, and none of these
// changes the generation, so the requeue is what brings it back to synced.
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
	// No resource manager yet; ensureConditions needs none on error.
	r.ensureConditions(ctx, nil, latest, err)
	setIAMRoleSelectorCondition(latest, selector)
	return r.HandleReconcileError(ctx, desired, latest, err)
}

// getRegion returns the region the resource exists in, or if it has yet to be
// created, the first of: its region annotation, its namespace's region
// annotation, the controller's --aws-region.
func (r *resourceReconciler) getRegion(
	res acktypes.AWSResource,
) ackv1alpha1.AWSRegion {
	if metadataRegion := res.Identifiers().Region(); metadataRegion != nil {
		return *metadataRegion
	}
	return r.targetRegion(res)
}

// targetRegion returns the region annotation, else the namespace's default region, else the controller's.
func (r *resourceReconciler) targetRegion(
	res acktypes.AWSResource,
) ackv1alpha1.AWSRegion {
	if region, ok := res.MetaObject().GetAnnotations()[ackv1alpha1.AnnotationRegion]; ok {
		return ackv1alpha1.AWSRegion(region)
	}
	ns := res.MetaObject().GetNamespace()
	if region, ok := r.namespaceValue(func(c *ackrtcache.NamespaceCache) (string, bool) {
		return c.GetDefaultRegion(ns)
	}); ok {
		return ackv1alpha1.AWSRegion(region)
	}
	return ackv1alpha1.AWSRegion(r.cfg.Region)
}

// getEndpointURL returns the namespace's endpoint URL, else the controller's.
func (r *resourceReconciler) getEndpointURL(
	res acktypes.AWSResource,
) string {
	namespace := res.MetaObject().GetNamespace()
	if endpointURL, ok := r.namespaceValue(func(c *ackrtcache.NamespaceCache) (string, bool) {
		return c.GetEndpointURL(namespace)
	}); ok {
		return endpointURL
	}
	return r.cfg.EndpointURL
}
