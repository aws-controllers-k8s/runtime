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

	corev1 "k8s.io/api/core/v1"
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	"github.com/aws-controllers-k8s/runtime/pkg/condition"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

func setIAMRoleSelectorCondition(r acktypes.AWSResource, selector *ackv1alpha1.IAMRoleSelector) {
	if selector == nil {
		return
	}

	message := fmt.Sprintf(condition.IAMRoleSelectedMessage, selector.Spec.ARN, selector.GetName(), selector.GetResourceVersion())
	condition.SetIAMRoleSelected(r, corev1.ConditionTrue, &condition.IAMRoleSelectedReason, &message)
}

func (r *resourceReconciler) handleCacheError(
	ctx context.Context,
	err error,
	desired acktypes.AWSResource,
) (ctrlrt.Result, error) {
	// TODO(a-hilaly): Refactor all the reconcile function to make it
	// easier to understand and maintain.
	reason := err.Error()
	latest := desired.DeepCopy()
	// set ResourceSynced condition to false with proper error message
	condition.SetSynced(latest, corev1.ConditionFalse, &condition.UnavailableIAMRoleMessage, &reason)
	return r.HandleReconcileError(ctx, desired, latest, requeue.NeededAfter(err, roleARNNotAvailableRequeueDelay))
}

// getOwnerAccountID returns the AWS account that owns the supplied resource.
// The function looks first to the default AWS account ID associated with the
// Kubernetes Namespace in which the CR was created, followed by the common
// `status.ackResourceMetadata` object, and finally the AWS Account in which the
// IAM Role that the service controller is in.
//
// This function is also returning a boolean stating whether the account ID
// is retrieved from the namespace annotations. This information is used to
// determine whether a role ARN should be assumed to manage the resource,
// which is typically found in the CARM ConfigMap.
//
// If the returned boolean is true, it means that the resource is owned by
// a different account than the controller's default account ID, and the
// controller should lookup the CARM ConfigMap.
func (r *resourceReconciler) getOwnerAccountID(
	res acktypes.AWSResource,
) (ackv1alpha1.AWSAccountID, bool) {
	// look for owner account id in the namespace annotations
	namespace := res.MetaObject().GetNamespace()
	accID, ok := r.carmCache.Namespaces.GetOwnerAccountID(namespace)
	if ok {
		return ackv1alpha1.AWSAccountID(accID), true
	}

	controllerAccountID := ackv1alpha1.AWSAccountID(r.cfg.AccountID)
	// look for owner account id in the resource status
	acctID := res.Identifiers().OwnerAccountID()
	if acctID != nil {
		return *acctID, *acctID != controllerAccountID
	}

	// use controller configuration
	return controllerAccountID, false
}

// getTeamID gets the team-id from the namespace annotation.
func (r *resourceReconciler) getTeamID(
	res acktypes.AWSResource,
) ackv1alpha1.TeamID {
	// look for team ID in the namespace annotations
	namespace := res.MetaObject().GetNamespace()
	namespacedTeamID, ok := r.carmCache.Namespaces.GetTeamID(namespace)
	if ok {
		return ackv1alpha1.TeamID(namespacedTeamID)
	}
	return ackv1alpha1.TeamID("")
}

// getRoleARN returns the Role ARN that should be assumed for the given accountID or teamID,
// from the appropriate configmap, in order to manage the resources.
func (r *resourceReconciler) getRoleARN(id string, cacheName string) (ackv1alpha1.AWSResourceName, error) {
	var cache *ackrtcache.CARMMap
	switch cacheName {
	case ackrtcache.ACKRoleTeamMap:
		cache = r.carmCache.Teams
	case ackrtcache.ACKRoleAccountMap:
		cache = r.carmCache.Accounts
	default:
		return "", fmt.Errorf("invalid cache name: %s", cacheName)
	}

	if r.cfg.FeatureGates.IsEnabled(featuregate.ServiceLevelCARM) {
		// use service level roleARN if present
		serviceID := r.sc.GetMetadata().ServiceAlias + "." + id
		if roleARN, err := cache.GetValue(serviceID); err == nil {
			return ackv1alpha1.AWSResourceName(roleARN), nil
		}
	}

	// otherwise use account/team level roleARN
	roleARN, err := cache.GetValue(id)
	if err != nil {
		return "", fmt.Errorf("retrieving role ARN for account/team ID %q from %q configmap: %v", id, cacheName, err)
	}
	return ackv1alpha1.AWSResourceName(roleARN), nil
}
