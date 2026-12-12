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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// TODO(jaypipes): Place this code somewhere separate
//     (michaelhtm)             ^ +1
//     (a-hilaly)               ^ +1

// Label keys used by the runtime
const (
	// LabelManagedBy is the standard Kubernetes label for indicating which tool manages a resource
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// LabelKroVersion is the kro-specific label for the kro version
	LabelKroVersion = "kro.run/kro-version"
	// LabelKroOwned is the legacy label for kro ownership (backward compatibility)
	LabelKroOwned = "kro.run/owned"
)

// Operation types for patch operations
const (
	OperationType_MetadataSpec = "metadata+spec"
	OperationType_Status       = "status"
)

// IsSynced returns true if the supplied AWSResource's CR and associated
// backend AWS service API resource are in sync.
func IsSynced(res acktypes.AWSResource) bool {
	for _, c := range res.Conditions() {
		if c.Type == ackv1alpha1.ConditionTypeResourceSynced {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// IsReadOnly returns true if the supplied AWSResource has an annotation
// indicating that it is in read-only mode.
func IsReadOnly(res acktypes.AWSResource) bool {
	mo := res.MetaObject()
	if mo == nil {
		// Should never happen... if it does, it's buggy code.
		panic("IsReadOnly received resource with nil RuntimeObject")
	}
	for k, v := range mo.GetAnnotations() {
		if k == ackv1alpha1.AnnotationReadOnly {
			return strings.ToLower(v) == "true"
		}
	}
	return false
}

// IsManagedBy returns true if the supplied AWSResource has a label
// indicating that it is managed by the specified manager.
// It checks for the standard Kubernetes label app.kubernetes.io/managed-by.
func IsManagedBy(res acktypes.AWSResource, manager string) bool {
	mo := res.MetaObject()
	if mo == nil {
		// Should never happen... if it does, it's buggy code.
		panic("IsManagedBy received resource with nil RuntimeObject")
	}
	labels := mo.GetLabels()
	if labels == nil {
		return false
	}
	managedBy, exists := labels[LabelManagedBy]
	return exists && managedBy == manager
}

// KROVersion returns the kro version from the resource labels.
// Returns empty string if the kro.run/kro-version label is not present.
func KROVersion(res acktypes.AWSResource) string {
	mo := res.MetaObject()
	if mo == nil {
		// Should never happen... if it does, it's buggy code.
		panic("KROVersion received resource with nil RuntimeObject")
	}
	labels := mo.GetLabels()
	if labels == nil {
		return ""
	}
	version := labels[LabelKroVersion]
	return version
}

// isKROManaged returns true if the labels indicate the resource is managed by kro.
// It checks for the standard Kubernetes label app.kubernetes.io/managed-by set to "kro",
// and falls back to kro.run/owned for backward compatibility.
func isKROManaged(labels map[string]string) bool {
	if labels == nil {
		return false
	}

	// Check standard Kubernetes label
	if managedBy, exists := labels[LabelManagedBy]; exists && managedBy == "kro" {
		return true
	}

	// Check legacy label for backward compatibility
	if owned, exists := labels[LabelKroOwned]; exists && owned == "true" {
		return true
	}

	return false
}

// getManagedBy returns the value of the app.kubernetes.io/managed-by label.
// Returns empty string if the label is not present.
func getManagedBy(labels map[string]string) string {
	if labels == nil {
		return ""
	}
	managedBy, _ := labels[LabelManagedBy]
	return managedBy
}

// getKROVersion returns the kro version from the labels map.
// Returns empty string if the kro.run/kro-version label is not present.
func getKROVersion(labels map[string]string) string {
	if labels == nil {
		return ""
	}
	version := labels[LabelKroVersion]
	return version
}

// patchObject performs a patch operation using context.WithoutCancel to prevent
// patch operations from being cancelled while preserving context values.
// It automatically determines whether to patch spec/metadata or status based on operationType.
//
// NOTE(rushmash91): The controller Pod's termination grace period acts as the
// effective timeout (terminationGracePeriodSeconds, 10s in the Helm chart) -
// no additional timeout needed to avoid interfering with normal Kubernetes client
// timeout/retry strategy.
func patchObject(
	ctx context.Context,
	kc client.Client,
	obj client.Object,
	patch client.Patch,
	operationType string,
) error {
	patchCtx := context.WithoutCancel(ctx)
	if operationType == OperationType_Status {
		return kc.Status().Patch(patchCtx, obj, patch)
	}
	return kc.Patch(patchCtx, obj, patch)
}

// withShutdownGrace returns a context that carries the values and the deadline
// of parent but is canceled only once grace has passed after parent is
// canceled. The returned CancelFunc releases the context and must be called
// when the work using it is done.
//
// controller-runtime cancels the context of in-flight reconciliations when the
// controller shuts down, and waits for them to return before it gives up the
// leader lease. With this context, a reconciliation that is almost done keeps
// its AWS calls and finishes with the right conditions instead of failing with
// "context canceled".
func withShutdownGrace(
	parent context.Context,
	grace time.Duration,
) (context.Context, context.CancelFunc) {
	ctx := context.WithoutCancel(parent)
	cancelDeadline := context.CancelFunc(func() {})
	if deadline, ok := parent.Deadline(); ok {
		ctx, cancelDeadline = context.WithDeadline(ctx, deadline)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stopGrace := context.AfterFunc(parent, func() {
		timer := time.AfterFunc(grace, func() {
			cancel(context.Cause(parent))
		})
		context.AfterFunc(ctx, func() { timer.Stop() })
	})
	return ctx, func() {
		stopGrace()
		cancel(nil)
		cancelDeadline()
	}
}

// patchWithRetry performs a patch operation with retry on conflicts using client-go's standard retry mechanism.
// This helps handle race conditions where multiple controllers try to update the same resource.
//
// When a conflict occurs (HTTP 409), it refreshes the resource version and retries the patch operation.
func patchWithRetry(
	ctx context.Context,
	kc client.Client,
	apiReader client.Reader,
	obj client.Object,
	patch client.Patch,
	logger acktypes.Logger,
	operationType string,
) error {
	attempt := 0

	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		attempt++

		// For retry attempts (after first attempt), refresh the object from the API server
		if attempt > 1 {
			logger.Debug(fmt.Sprintf("%s patch conflict detected, refreshing resource version", operationType),
				"attempt", attempt,
				"object", client.ObjectKeyFromObject(obj))

			key := client.ObjectKeyFromObject(obj)
			freshObject := obj.DeepCopyObject().(client.Object)

			err := apiReader.Get(ctx, key, freshObject)
			if err != nil {
				logger.Info(fmt.Sprintf("failed to refresh resource version during %s patch retry", operationType),
					"attempt", attempt,
					"object", key,
					"error", err.Error())
				return err
			}

			// Update the resource version on our object
			obj.SetResourceVersion(freshObject.GetResourceVersion())
		}

		err := patchObject(ctx, kc, obj, patch, operationType)
		if err == nil && attempt > 1 {
			logger.Debug(fmt.Sprintf("%s patch succeeded after retry", operationType),
				"attempts", attempt,
				"object", client.ObjectKeyFromObject(obj))
		}

		if err != nil && attempt == 1 {
			logger.Debug(fmt.Sprintf("%s patch failed on first attempt", operationType),
				"object", client.ObjectKeyFromObject(obj),
				"error", err.Error())
		}

		return err
	})
}

// patchMetadataAndSpec performs a patch operation using client-go's standard retry mechanism on conflicts.
func patchMetadataAndSpec(
	ctx context.Context,
	kc client.Client,
	obj client.Object,
	patch client.Patch,
) error {
	return patchObject(ctx, kc, obj, patch, OperationType_MetadataSpec)
}

// patchStatus performs a status patch operation using client-go's standard retry mechanism on conflicts.
func patchStatus(
	ctx context.Context,
	kc client.Client,
	apiReader client.Reader,
	obj client.Object,
	patch client.Patch,
	logger acktypes.Logger,
) error {
	return patchWithRetry(ctx, kc, apiReader, obj, patch, logger, OperationType_Status)
}
