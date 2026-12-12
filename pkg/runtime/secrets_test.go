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
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlrtzap "sigs.k8s.io/controller-runtime/pkg/log/zap"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ctrlrtclientmock "github.com/aws-controllers-k8s/runtime/mocks/controller-runtime/pkg/client"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
)

// secretReconciler builds a minimal reconciler with the supplied
// cross-namespace flag and a mocked apiReader for exercising
// SecretValueFromReference.
func secretReconciler(
	enableCrossNamespace bool,
) (*reconciler, *ctrlrtclientmock.Reader) {
	zapOptions := ctrlrtzap.Options{Development: true, Level: zapcore.InfoLevel}
	logger := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&zapOptions))
	apiReader := &ctrlrtclientmock.Reader{}
	r := &reconciler{
		apiReader: apiReader,
		log:       logger,
		cfg: ackcfg.Config{
			EnableCrossNamespace: enableCrossNamespace,
		},
	}
	return r, apiReader
}

// expectSecretGet wires the mocked apiReader to return an Opaque secret with
// the supplied key/value for a Get against the given namespace/name.
func expectSecretGet(
	apiReader *ctrlrtclientmock.Reader,
	namespace, name, key, value string,
) {
	apiReader.On(
		"Get", mock.Anything,
		types.NamespacedName{Namespace: namespace, Name: name},
		mock.AnythingOfType("*v1.Secret"),
	).Run(func(args mock.Arguments) {
		secret := args.Get(2).(*corev1.Secret)
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{key: []byte(value)}
	}).Return(nil)
}

func ctxWithNamespace(ns string) context.Context {
	return context.WithValue(context.Background(), "resourceNamespace", ns)
}

func newSecretRef(namespace, name, key string) *ackv1alpha1.SecretKeyReference {
	ref := &ackv1alpha1.SecretKeyReference{Key: key}
	ref.Namespace = namespace
	ref.Name = name
	return ref
}

func TestSecretValueFromReference_SameNamespace(t *testing.T) {
	r, apiReader := secretReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "pw", "value")

	// Empty namespace falls back to the owner namespace; allowed regardless
	// of the flag.
	val, err := r.SecretValueFromReference(ctx, newSecretRef("", "sec", "pw"))

	require.NoError(t, err)
	assert.Equal(t, "value", val)
}

func TestSecretValueFromReference_ExplicitSameNamespace(t *testing.T) {
	r, apiReader := secretReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "pw", "value")

	val, err := r.SecretValueFromReference(ctx, newSecretRef("ns-a", "sec", "pw"))

	require.NoError(t, err)
	assert.Equal(t, "value", val)
}

func TestSecretValueFromReference_CrossNamespace_FlagDisabled(t *testing.T) {
	r, _ := secretReconciler(false)
	ctx := ctxWithNamespace("ns-a")

	val, err := r.SecretValueFromReference(ctx, newSecretRef("ns-b", "sec", "pw"))

	require.Error(t, err)
	assert.Empty(t, val)
	// The error must be terminal so the caller's condition machinery sets
	// ACK.Terminal, and must wrap the cross-namespace sentinel.
	var termErr *ackerr.TerminalError
	assert.True(t, errors.As(err, &termErr),
		"expected a terminal error, got %T", err)
	assert.True(t,
		errors.Is(err, ackerr.ResourceReferenceCrossNamespaceNotAllowed),
		"error should wrap the cross-namespace sentinel: %v", err)
}

func TestSecretValueFromReference_CrossNamespace_FlagEnabled(t *testing.T) {
	r, apiReader := secretReconciler(true)
	ctx := ctxWithNamespace("ns-a")
	// With the flag enabled the secret is fetched from the target namespace.
	expectSecretGet(apiReader, "ns-b", "sec", "pw", "value")

	val, err := r.SecretValueFromReference(ctx, newSecretRef("ns-b", "sec", "pw"))

	require.NoError(t, err)
	assert.Equal(t, "value", val)
}

func TestSecretValueFromReference_NilRef(t *testing.T) {
	r, _ := secretReconciler(false)
	val, err := r.SecretValueFromReference(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, val)
}

// secretWriteReconciler adds a kube client mock accepting any Patch.
func secretWriteReconciler(
	enableCrossNamespace bool,
) (*reconciler, *ctrlrtclientmock.Reader, *ctrlrtclientmock.Client) {
	r, apiReader := secretReconciler(enableCrossNamespace)
	kc := &ctrlrtclientmock.Client{}
	kc.On("Patch", mock.Anything, mock.AnythingOfType("*v1.Secret"), mock.Anything).Return(nil)
	r.kc = kc
	return r, apiReader, kc
}

// assertSecretPatched asserts that exactly one Patch carried key=value. The
// target namespace is pinned by the NamespacedName given to expectSecretGet.
func assertSecretPatched(
	t *testing.T,
	kc *ctrlrtclientmock.Client,
	key, value string,
) {
	t.Helper()
	kc.AssertNumberOfCalls(t, "Patch", 1)
	secret := kc.Calls[0].Arguments.Get(1).(*corev1.Secret)
	assert.Equal(t, value, string(secret.Data[key]))
}

func TestWriteToSecret_EmptyNamespace(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "old", "x")

	// Empty namespace falls back to the owner namespace.
	err := r.WriteToSecret(ctx, "value", "", "sec", "tls.crt")

	require.NoError(t, err)
	assertSecretPatched(t, kc, "tls.crt", "value")
}

func TestWriteToSecret_ExplicitSameNamespace(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(false)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-a", "sec", "old", "x")

	err := r.WriteToSecret(ctx, "value", "ns-a", "sec", "tls.crt")

	require.NoError(t, err)
	assertSecretPatched(t, kc, "tls.crt", "value")
}

func TestWriteToSecret_CrossNamespace_FlagDisabled(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(false)
	ctx := ctxWithNamespace("ns-a")

	err := r.WriteToSecret(ctx, "value", "ns-b", "sec", "tls.crt")

	require.Error(t, err)
	var termErr *ackerr.TerminalError
	assert.True(t, errors.As(err, &termErr),
		"expected a terminal error, got %T", err)
	assert.True(t,
		errors.Is(err, ackerr.ResourceReferenceCrossNamespaceNotAllowed),
		"error should wrap the cross-namespace sentinel: %v", err)
	// The target Secret is neither read nor written.
	apiReader.AssertNotCalled(t, "Get", mock.Anything, mock.Anything, mock.Anything)
	kc.AssertNotCalled(t, "Patch", mock.Anything, mock.Anything, mock.Anything)
}

func TestWriteToSecret_CrossNamespace_FlagEnabled(t *testing.T) {
	r, apiReader, kc := secretWriteReconciler(true)
	ctx := ctxWithNamespace("ns-a")
	expectSecretGet(apiReader, "ns-b", "sec", "old", "x")

	err := r.WriteToSecret(ctx, "value", "ns-b", "sec", "tls.crt")

	require.NoError(t, err)
	assertSecretPatched(t, kc, "tls.crt", "value")
}

// fakeSecretReconciler builds a reconciler on a fake API server whose reads
// fail with getErr when it is set.
func fakeSecretReconciler(t *testing.T, getErr error, objs ...client.Object) (*reconciler, *atomic.Int32) {
	t.Helper()
	scheme := k8sruntime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	reader := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if getErr != nil {
				return getErr
			}
			return c.Get(ctx, k, o, opts...)
		},
	})
	patches := &atomic.Int32{}
	kc := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			patches.Add(1)
			return c.Patch(ctx, o, p, opts...)
		},
	})
	return &reconciler{kc: kc, apiReader: reader, log: ctrlrtzap.New()}, patches
}

func typedSecret(typ corev1.SecretType) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "sec"},
		Type:       typ,
		Data:       map[string][]byte{"pw": []byte("v")},
	}
}

func TestSecretValueFromReference_GetAndType(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "sec", errors.New("rbac"))
	for _, tc := range []struct {
		name          string
		getErr        error
		objs          []client.Object
		want          string
		wantErr       error
		wantForbidden bool
	}{
		{name: "opaque secret", objs: []client.Object{typedSecret(corev1.SecretTypeOpaque)}, want: "v"},
		{name: "untyped secret is treated as opaque", objs: []client.Object{typedSecret("")}, want: "v"},
		{name: "non-opaque secret", objs: []client.Object{typedSecret(corev1.SecretTypeTLS)}, wantErr: ackerr.SecretTypeNotSupported},
		{name: "missing secret", wantErr: ackerr.SecretNotFound},
		{name: "forbidden is not reported as not found", getErr: forbidden, wantForbidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := fakeSecretReconciler(t, tc.getErr, tc.objs...)

			got, err := r.SecretValueFromReference(ctxWithNamespace("a"), newSecretRef("", "sec", "pw"))

			switch {
			case tc.wantForbidden:
				require.Error(t, err)
				assert.True(t, apierrors.IsForbidden(err))
				assert.NotErrorIs(t, err, ackerr.SecretNotFound)
				var terminal *ackerr.TerminalError
				assert.False(t, errors.As(err, &terminal))
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestWriteToSecret_GetErrors(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "sec", errors.New("rbac"))
	for _, tc := range []struct {
		name          string
		getErr        error
		objs          []client.Object
		wantErr       error
		wantForbidden bool
	}{
		{name: "existing secret is patched", objs: []client.Object{typedSecret(corev1.SecretTypeOpaque)}},
		{name: "missing secret", wantErr: ackerr.SecretNotFound},
		{name: "forbidden is not reported as not found", getErr: forbidden, wantForbidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, patches := fakeSecretReconciler(t, tc.getErr, tc.objs...)

			err := r.WriteToSecret(ctxWithNamespace("a"), "val", "", "sec", "pw")

			switch {
			case tc.wantForbidden:
				require.Error(t, err)
				assert.True(t, apierrors.IsForbidden(err))
				assert.NotErrorIs(t, err, ackerr.SecretNotFound)
				var terminal *ackerr.TerminalError
				assert.False(t, errors.As(err, &terminal))
				assert.Zero(t, patches.Load())
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				assert.Zero(t, patches.Load())
			default:
				require.NoError(t, err)
				assert.EqualValues(t, 1, patches.Load())
			}
		})
	}
}
