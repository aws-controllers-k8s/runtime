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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
)

// SecretValueFromReference fetches the value of a Secret given a
// SecretKeyReference.
func (r *reconciler) SecretValueFromReference(
	ctx context.Context,
	ref *ackv1alpha1.SecretKeyReference,
) (string, error) {

	if ref == nil {
		return "", nil
	}

	// During the reconcile process, the resourceNamespace is stored in the context
	// and can be used to fetch the secret if the namespace is not provided in the
	// SecretKeyReference.
	//
	// NOTE(a-hilaly): When refactoring the runtime, we might want to consider passing
	// the ObjectMeta in the context.
	ownerNamespace := ""
	ctxResourceNamespace := ctx.Value("resourceNamespace")
	if ctxResourceNamespace != nil {
		if ctxNamespace, ok := ctxResourceNamespace.(string); ok {
			ownerNamespace = ctxNamespace
		}
	}

	// Validate cross-namespace access. Performing this here (rather than in
	// generated code) ensures every caller is covered, including custom
	// update functions and hooks that call SecretValueFromReference directly.
	//
	// When the flag is disabled and the secret targets a different namespace,
	// a terminal error is returned; the caller's condition-handling machinery
	// sets the ACK.Terminal condition from the error message.
	namespace, _, err := ValidateCrossNamespaceReferenceString(
		r.cfg.EnableCrossNamespace,
		ownerNamespace,
		ref.Namespace,
		ref.Name,
	)
	if err != nil {
		return "", ackerr.NewTerminalError(err)
	}
	nsn := client.ObjectKey{
		Namespace: namespace,
		Name:      ref.Name,
	}
	var secret corev1.Secret
	if err := r.apiReader.Get(ctx, nsn, &secret); err != nil {
		return "", ackerr.SecretNotFound
	}

	// Currently we have only Opaque secrets in scope.
	if secret.Type != corev1.SecretTypeOpaque {
		return "", ackerr.SecretTypeNotSupported
	}

	if value, ok := secret.Data[ref.Key]; ok {
		valuestr := string(value)
		return valuestr, nil
	}

	return "", ackerr.SecretNotFound
}

// WriteToSecret writes a value to a Secret given the namespace, name,
// and key of the Secret. An empty namespace means the resource's namespace.
func (r *reconciler) WriteToSecret(
	ctx context.Context,
	sourceValue string,
	namespace string,
	name string,
	key string,
) error {

	ownerNamespace := ""
	ctxResourceNamespace := ctx.Value("resourceNamespace")
	if ctxResourceNamespace != nil {
		if ctxNamespace, ok := ctxResourceNamespace.(string); ok {
			ownerNamespace = ctxNamespace
		}
	}

	// Apply the same cross-namespace policy as SecretValueFromReference, so
	// every caller that exports a value is covered.
	namespace, _, err := ValidateCrossNamespaceReferenceString(
		r.cfg.EnableCrossNamespace,
		ownerNamespace,
		namespace,
		name,
	)
	if err != nil {
		return ackerr.NewTerminalError(err)
	}

	// Get the initial secret
	nsn := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}

	secret := &corev1.Secret{}
	err = r.apiReader.Get(ctx, nsn, secret)
	if err != nil {
		return ackerr.SecretNotFound
	}

	// Update the field
	patch := client.StrategicMergeFrom(secret.DeepCopy())
	if secret.Data == nil {
		secret.Data = make(map[string][]byte, 1)
	}
	secret.Data[key] = []byte(sourceValue)

	err = r.kc.Patch(ctx, secret, patch)
	if err != nil {
		return err
	}

	return nil
}
