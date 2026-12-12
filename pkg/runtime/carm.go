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
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	corev1 "k8s.io/api/core/v1"
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// target is the account, region and role a resource is reconciled with.
type target struct {
	account  ackv1alpha1.AWSAccountID
	region   ackv1alpha1.AWSRegion
	roleARN  ackv1alpha1.AWSResourceName
	selector *ackv1alpha1.IAMRoleSelector
}

// waitForCache means a cache is not ready to say which role to use.
type waitForCache struct{ msg string }

func (e *waitForCache) Error() string { return e.msg }

// roleUnavailable means no role is available for the resource's account.
type roleUnavailable struct{ err error }

func (e *roleUnavailable) Error() string { return e.err.Error() }

// resolveTarget returns the account, region and role to reconcile desired
// with, from IAMRoleSelectors when that feature gate is enabled, else CARM.
func (r *resourceReconciler) resolveTarget(
	ctx context.Context,
	desired acktypes.AWSResource,
) (target, error) {
	if r.cfg.FeatureGates.IsEnabled(featuregate.IAMRoleSelector) {
		return r.selectorTarget(ctx, desired)
	}
	return r.carmTarget(desired)
}

// selectorTarget uses the role of the IAMRoleSelector matching desired, or
// the controller's own role when none matches.
func (r *resourceReconciler) selectorTarget(
	ctx context.Context,
	desired acktypes.AWSResource,
) (target, error) {
	t := target{account: ackv1alpha1.AWSAccountID(r.cfg.AccountID)}
	ns := desired.MetaObject().GetNamespace()
	if r.irsCache.Namespaces.Missing(ns) {
		return t, &waitForCache{fmt.Sprintf("namespace %q is not in the cache yet", ns)}
	}
	// Before the cache syncs no selector matches, so wait rather than use the controller's role.
	if !r.irsCache.HasSynced() {
		return t, &waitForCache{"IAMRoleSelector cache has not synced yet"}
	}
	selector, err := r.matchIAMRoleSelector(desired)
	if err != nil {
		return t, err
	}
	if selector != nil {
		rlog := ackrtlog.FromContext(ctx)
		rlog.WithValues("iam_role_selector", selector.Name)
		rlog.Info("using role ARN from IAMRoleSelector")
		t.selector = selector
		t.roleARN = ackv1alpha1.AWSResourceName(selector.Spec.ARN)
		if t.account, err = accountFromRoleARN(t.roleARN, fmt.Sprintf("IAMRoleSelector %q", selector.Name)); err != nil {
			return t, err
		}
	}
	t.region = r.getRegion(desired)
	return t, nil
}

// carmTarget uses the CARM role for desired's team or account.
//
// It never falls back to the controller's own role for a resource in another
// account: those credentials would not find it, and the resource would be
// created again, or orphaned on delete.
func (r *resourceReconciler) carmTarget(desired acktypes.AWSResource) (target, error) {
	var t target
	ns := desired.MetaObject().GetNamespace()
	if r.carmCache.Namespaces.Missing(ns) {
		return t, &waitForCache{fmt.Sprintf("namespace %q is not in the cache yet", ns)}
	}
	t.account, _ = r.getOwnerAccountID(desired)
	roleARN, carmMap, err := r.carmRoleARN(desired)
	if err != nil {
		return t, &roleUnavailable{err}
	}
	if carmMap != "" {
		t.roleARN = roleARN
		if t.account, err = accountFromRoleARN(roleARN, fmt.Sprintf("%q configmap", carmMap)); err != nil {
			return t, err
		}
	}
	if t.roleARN == "" && string(t.account) != r.cfg.AccountID && r.callsAWS(desired) {
		return t, &roleUnavailable{fmt.Errorf("no IAM role is available for account %s", t.account)}
	}
	t.region = r.getRegion(desired)
	return t, nil
}

// carmRoleARN returns the CARM role ARN for desired and its configmap, or an empty configmap if CARM does not apply.
func (r *resourceReconciler) carmRoleARN(
	desired acktypes.AWSResource,
) (ackv1alpha1.AWSResourceName, string, error) {
	if teamID := r.getTeamID(desired); teamID != "" && r.cfg.FeatureGates.IsEnabled(featuregate.TeamLevelCARM) {
		roleARN, err := r.getRoleARN(string(teamID), ackrtcache.ACKRoleTeamMap)
		return roleARN, ackrtcache.ACKRoleTeamMap, err
	}
	if acctID, needCARMLookup := r.getOwnerAccountID(desired); needCARMLookup && r.cfg.EnableCARM {
		roleARN, err := r.getRoleARN(string(acctID), ackrtcache.ACKRoleAccountMap)
		// The controller's own account needs no CARM entry.
		if err != nil && string(acctID) == r.cfg.AccountID {
			return "", "", nil
		}
		return roleARN, ackrtcache.ACKRoleAccountMap, err
	}
	return "", "", nil
}

// handleCacheError marks desired not synced because its CARM role is unavailable, and requeues it.
func (r *resourceReconciler) handleCacheError(
	ctx context.Context,
	err error,
	desired acktypes.AWSResource,
) (ctrlrt.Result, error) {
	r.resetConditions(ctx, desired)
	reason := err.Error()
	latest := desired.DeepCopy()
	ackcondition.SetSynced(latest, corev1.ConditionFalse, &ackcondition.UnavailableIAMRoleMessage, &reason)
	r.ensureConditions(ctx, nil, latest, err)
	return r.HandleReconcileError(ctx, desired, latest, requeue.NeededAfter(err, roleARNNotAvailableRequeueDelay))
}

// getOwnerAccountID returns the account that owns the resource: the
// namespace's, else the one in its status, else the controller's.
//
// The boolean is true when the account came from the namespace, which means
// it may differ from the controller's and its role is looked up in CARM.
func (r *resourceReconciler) getOwnerAccountID(
	res acktypes.AWSResource,
) (ackv1alpha1.AWSAccountID, bool) {
	namespace := res.MetaObject().GetNamespace()
	accID, ok := r.carmCache.Namespaces.GetOwnerAccountID(namespace)
	if ok {
		return ackv1alpha1.AWSAccountID(accID), true
	}

	controllerAccountID := ackv1alpha1.AWSAccountID(r.cfg.AccountID)
	acctID := res.Identifiers().OwnerAccountID()
	if acctID != nil {
		return *acctID, *acctID != controllerAccountID
	}

	return controllerAccountID, false
}

// getTeamID gets the team-id from the namespace annotation.
func (r *resourceReconciler) getTeamID(
	res acktypes.AWSResource,
) ackv1alpha1.TeamID {
	teamID, _ := r.carmCache.Namespaces.GetTeamID(res.MetaObject().GetNamespace())
	return ackv1alpha1.TeamID(teamID)
}

// getRoleARN returns the role ARN for id from the named CARM cache.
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
		serviceID := r.sc.GetMetadata().ServiceAlias + "." + id
		if roleARN, err := cache.GetValue(serviceID); err == nil {
			return ackv1alpha1.AWSResourceName(roleARN), nil
		}
	}

	roleARN, err := cache.GetValue(id)
	if err != nil {
		return "", fmt.Errorf("retrieving role ARN for account/team ID %q from %q configmap: %v", id, cacheName, err)
	}
	return ackv1alpha1.AWSResourceName(roleARN), nil
}

// matchIAMRoleSelector returns the IAMRoleSelector matching desired, nil if none; more than one is an error.
func (r *resourceReconciler) matchIAMRoleSelector(
	desired acktypes.AWSResource,
) (*ackv1alpha1.IAMRoleSelector, error) {
	selectors, err := r.irsCache.Matches(desired.RuntimeObject())
	if err != nil {
		return nil, fmt.Errorf("checking for matching IAMRoleSelectors: %w", err)
	}
	switch len(selectors) {
	case 0:
		return nil, nil
	case 1:
		return selectors[0], nil
	default:
		names := make([]string, len(selectors))
		for i, s := range selectors {
			names[i] = s.Name
		}
		sort.Strings(names)
		return nil, fmt.Errorf("cannot determine which IAMRoleSelector to use. Conflicting IAMRoleSelectors: [%s]",
			strings.Join(names, ", "))
	}
}

// namespaceValue returns a namespace setting from the CARM cache, falling back to the IAMRoleSelector cache.
func (r *resourceReconciler) namespaceValue(
	get func(*ackrtcache.NamespaceCache) (string, bool),
) (string, bool) {
	if v, ok := get(r.carmCache.Namespaces); ok {
		return v, true
	}
	return get(r.irsCache.Namespaces)
}

// accountFromRoleARN returns the account ID of roleARN, which came from source.
func accountFromRoleARN(roleARN ackv1alpha1.AWSResourceName, source string) (ackv1alpha1.AWSAccountID, error) {
	parsed, err := arn.Parse(string(roleARN))
	if err != nil {
		return "", fmt.Errorf("parsing role ARN %q from %s: %v", roleARN, source, err)
	}
	return ackv1alpha1.AWSAccountID(parsed.AccountID), nil
}

func setIAMRoleSelectorCondition(r acktypes.AWSResource, selector *ackv1alpha1.IAMRoleSelector) {
	if selector == nil {
		return
	}

	message := fmt.Sprintf(ackcondition.IAMRoleSelectedMessage, selector.Spec.ARN, selector.GetName(), selector.GetResourceVersion())
	ackcondition.SetIAMRoleSelected(r, corev1.ConditionTrue, &ackcondition.IAMRoleSelectedReason, &message)
}
