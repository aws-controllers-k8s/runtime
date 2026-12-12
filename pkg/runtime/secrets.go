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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
)

// SecretValueFromReference returns the value of the referenced Secret key.
func (r *reconciler) SecretValueFromReference(
	ctx context.Context,
	ref *ackv1alpha1.SecretKeyReference,
) (string, error) {

	if ref == nil {
		return "", nil
	}

	// Checked here so every caller, hooks included, is covered.
	namespace, _, err := ValidateCrossNamespaceReferenceString(
		r.cfg.EnableCrossNamespace,
		resourceNamespaceFrom(ctx),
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
		return "", secretGetError(nsn, err)
	}

	// Currently we have only Opaque secrets in scope; the apiserver defaults an empty type to Opaque.
	if secret.Type != "" && secret.Type != corev1.SecretTypeOpaque {
		return "", ackerr.SecretTypeNotSupported
	}

	if value, ok := secret.Data[ref.Key]; ok {
		return string(value), nil
	}

	return "", ackerr.SecretNotFound
}

// WriteToSecret writes value to a Secret key; an empty namespace means the resource's.
func (r *reconciler) WriteToSecret(
	ctx context.Context,
	sourceValue string,
	namespace string,
	name string,
	key string,
) error {
	namespace, _, err := ValidateCrossNamespaceReferenceString(
		r.cfg.EnableCrossNamespace,
		resourceNamespaceFrom(ctx),
		namespace,
		name,
	)
	if err != nil {
		return ackerr.NewTerminalError(err)
	}

	nsn := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}

	secret := &corev1.Secret{}
	err = r.apiReader.Get(ctx, nsn, secret)
	if err != nil {
		return secretGetError(nsn, err)
	}

	patch := client.StrategicMergeFrom(secret.DeepCopy())
	if secret.Data == nil {
		secret.Data = make(map[string][]byte, 1)
	}
	secret.Data[key] = []byte(sourceValue)

	return r.kc.Patch(ctx, secret, patch)
}

// secretGetError maps a NotFound to SecretNotFound and wraps any other error,
// such as Forbidden, so it is not misreported as a missing Secret.
func secretGetError(nsn types.NamespacedName, err error) error {
	if apierrors.IsNotFound(err) {
		return ackerr.SecretNotFound
	}
	return fmt.Errorf("getting secret %s: %w", nsn, err)
}

// resourceNamespaceFrom returns the reconciled resource's namespace, or "".
func resourceNamespaceFrom(ctx context.Context) string {
	ns, _ := ctx.Value("resourceNamespace").(string)
	return ns
}
