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

package iamroleselector

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/zapr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	k8scache "k8s.io/client-go/tools/cache"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
)

var (
	testGVR = schema.GroupVersionResource{
		Group:    "services.k8s.aws",
		Version:  "v1alpha1",
		Resource: "iamroleselectors",
	}
)

// TestCache_Matches tests the top-level Matches function
func TestCache_Matches(t *testing.T) {
	// Setup with proper list kind mapping
	scheme := runtime.NewScheme()
	watcher := watch.NewFake()

	// Create fake client with list kind mapping
	gvrToListKind := map[schema.GroupVersionResource]string{
		testGVR: "IAMRoleSelectorList",
	}
	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind)
	client.PrependWatchReactor("iamroleselectors", k8stesting.DefaultWatchReactor(watcher, nil))

	k8sClient := k8sfake.NewSimpleClientset()
	serveIAMRoleSelectors(k8sClient)
	k8sClient.PrependWatchReactor("production", k8stesting.DefaultWatchReactor(watcher, nil))

	logger := zapr.NewLogger(zap.NewNop())
	cache := NewCache(logger)

	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })

	cache.Run(client, k8sClient, stopCh)

	// Wait for cache to sync
	require.Eventually(t, func() bool {
		return cache.HasSynced()
	}, 5*time.Second, 10*time.Millisecond)

	// Create test selectors
	selector1 := createSelector("prod-s3", ackv1alpha1.IAMRoleSelector{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-s3"},
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN: "arn:aws:iam::123456789012:role/prod-s3-role",
			NamespaceSelector: ackv1alpha1.NamespaceSelector{
				Names: []string{"production"},
			},
			ResourceTypeSelector: []ackv1alpha1.GroupVersionKind{
				{Kind: "Bucket"},
			},
		},
	})

	selector2 := createSelector("all-rds", ackv1alpha1.IAMRoleSelector{
		ObjectMeta: metav1.ObjectMeta{Name: "all-rds"},
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN: "arn:aws:iam::123456789012:role/rds-role",
			ResourceTypeSelector: []ackv1alpha1.GroupVersionKind{
				{
					Group: "rds.services.k8s.aws",
					Kind:  "DBInstance",
				},
			},
		},
	})

	selector3 := createSelector("label-based", ackv1alpha1.IAMRoleSelector{
		ObjectMeta: metav1.ObjectMeta{Name: "label-based"},
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN: "arn:aws:iam::123456789012:role/team-role",
			NamespaceSelector: ackv1alpha1.NamespaceSelector{
				LabelSelector: ackv1alpha1.LabelSelector{
					MatchLabels: map[string]string{
						"team": "platform",
					},
				},
			},
		},
	})

	selector4 := createSelector("resource-label-based", ackv1alpha1.IAMRoleSelector{
		ObjectMeta: metav1.ObjectMeta{Name: "resource-label-based"},
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN: "arn:aws:iam::123456789012:role/labeled-resources-role",
			ResourceLabelSelector: ackv1alpha1.LabelSelector{
				MatchLabels: map[string]string{
					"app":  "myapp",
					"tier": "backend",
				},
			},
		},
	})

	// Simulate adding selectors via watcher
	watcher.Add(selector1)
	watcher.Add(selector2)
	watcher.Add(selector3)
	watcher.Add(selector4)

	// Wait for cache to process
	time.Sleep(100 * time.Millisecond)

	// Test cases
	tests := []struct {
		name      string
		resource  runtime.Object
		wantCount int
		wantARNs  []string
	}{
		{
			name:      "matches production S3 bucket",
			resource:  mockResource("production", "s3.services.k8s.aws", "v1alpha1", "Bucket", nil),
			wantCount: 1,
			wantARNs:  []string{"arn:aws:iam::123456789012:role/prod-s3-role"},
		},
		{
			name:      "matches RDS in any namespace",
			resource:  mockResource("default", "rds.services.k8s.aws", "v1alpha1", "DBInstance", nil),
			wantCount: 1,
			wantARNs:  []string{"arn:aws:iam::123456789012:role/rds-role"},
		},
		{
			name:      "no match for wrong namespace",
			resource:  mockResource("development", "s3.services.k8s.aws", "v1alpha1", "Bucket", nil),
			wantCount: 0,
		},
		{
			name:      "no match for wrong resource type",
			resource:  mockResource("production", "dynamodb.services.k8s.aws", "v1alpha1", "Table", nil),
			wantCount: 0,
		},
		{
			name: "matches resource by labels",
			resource: mockResource("default", "s3.services.k8s.aws", "v1alpha1", "Bucket", map[string]string{
				"app":   "myapp",
				"tier":  "backend",
				"extra": "label",
			}),
			wantCount: 1,
			wantARNs:  []string{"arn:aws:iam::123456789012:role/labeled-resources-role"},
		},
		{
			name: "does not match resource with wrong labels",
			resource: mockResource("default", "s3.services.k8s.aws", "v1alpha1", "Bucket", map[string]string{
				"app":  "otherapp",
				"tier": "backend",
			}),
			wantCount: 0,
		},
		{
			name: "does not match resource with missing labels",
			resource: mockResource("default", "s3.services.k8s.aws", "v1alpha1", "Bucket", map[string]string{
				"app": "myapp",
				// missing "tier" label
			}),
			wantCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matches, err := cache.Matches(tt.resource)
			require.NoError(t, err)
			require.Len(t, matches, tt.wantCount)

			for i, wantARN := range tt.wantARNs {
				require.Equal(t, wantARN, matches[i].Spec.ARN)
			}
		})
	}

	// Test invalid selector handling
	t.Run("invalid selector not cached", func(t *testing.T) {
		invalidSelector := createSelector("invalid", ackv1alpha1.IAMRoleSelector{
			ObjectMeta: metav1.ObjectMeta{Name: "invalid"},
			Spec: ackv1alpha1.IAMRoleSelectorSpec{
				ARN: "", // Invalid - empty ARN
			},
		})

		watcher.Add(invalidSelector)
		time.Sleep(100 * time.Millisecond)

		// Should not be in cache
		_, found := cache.GetSelector("invalid")
		require.False(t, found)
	})

	// Test update to invalid
	t.Run("update valid to invalid removes from cache", func(t *testing.T) {
		validSelector := createSelector("update-test", ackv1alpha1.IAMRoleSelector{
			ObjectMeta: metav1.ObjectMeta{Name: "update-test"},
			Spec: ackv1alpha1.IAMRoleSelectorSpec{
				ARN: "arn:aws:iam::123456789012:role/test-role",
			},
		})

		watcher.Add(validSelector)
		time.Sleep(100 * time.Millisecond)

		// Should be cached
		_, found := cache.GetSelector("update-test")
		require.True(t, found)

		// Update to invalid
		invalidUpdate := createSelector("update-test", ackv1alpha1.IAMRoleSelector{
			ObjectMeta: metav1.ObjectMeta{Name: "update-test"},
			Spec: ackv1alpha1.IAMRoleSelectorSpec{
				ARN: "not-an-arn", // Invalid ARN format
			},
		})

		watcher.Modify(invalidUpdate)
		time.Sleep(100 * time.Millisecond)

		// Should be removed
		_, found = cache.GetSelector("update-test")
		require.False(t, found)
	})

	// Test deletion
	t.Run("delete removes from cache", func(t *testing.T) {
		watcher.Delete(selector1)
		time.Sleep(100 * time.Millisecond)

		_, found := cache.GetSelector("prod-s3")
		require.False(t, found)
	})
}

// Helper functions

func createSelector(name string, selector ackv1alpha1.IAMRoleSelector) *unstructured.Unstructured {
	obj, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&selector)
	u := &unstructured.Unstructured{Object: obj}
	u.SetAPIVersion("services.k8s.aws/v1alpha1")
	u.SetKind("IAMRoleSelector")
	u.SetName(name)
	return u
}

func mockResource(namespace, group, version, kind string, labels map[string]string) runtime.Object {
	return &testResource{
		namespace: namespace,
		labels:    labels,
		gvk: schema.GroupVersionKind{
			Group:   group,
			Version: version,
			Kind:    kind,
		},
	}
}

// Minimal test resource implementation
type testResource struct {
	namespace string
	labels    map[string]string
	gvk       schema.GroupVersionKind
}

func (r *testResource) GetObjectKind() schema.ObjectKind {
	return &testObjectKind{gvk: r.gvk}
}

func (r *testResource) DeepCopyObject() runtime.Object {
	return r
}

func (r *testResource) GetNamespace() string {
	return r.namespace
}

func (r *testResource) SetNamespace(string)                           {}
func (r *testResource) GetName() string                               { return "test" }
func (r *testResource) SetName(string)                                {}
func (r *testResource) GetGenerateName() string                       { return "" }
func (r *testResource) SetGenerateName(string)                        {}
func (r *testResource) GetUID() types.UID                             { return "test-uid" }
func (r *testResource) SetUID(types.UID)                              {}
func (r *testResource) GetResourceVersion() string                    { return "1" }
func (r *testResource) SetResourceVersion(string)                     {}
func (r *testResource) GetGeneration() int64                          { return 1 }
func (r *testResource) SetGeneration(int64)                           {}
func (r *testResource) GetSelfLink() string                           { return "" }
func (r *testResource) SetSelfLink(string)                            {}
func (r *testResource) GetCreationTimestamp() metav1.Time             { return metav1.Time{} }
func (r *testResource) SetCreationTimestamp(metav1.Time)              {}
func (r *testResource) GetDeletionTimestamp() *metav1.Time            { return nil }
func (r *testResource) SetDeletionTimestamp(*metav1.Time)             {}
func (r *testResource) GetDeletionGracePeriodSeconds() *int64         { return nil }
func (r *testResource) SetDeletionGracePeriodSeconds(*int64)          {}
func (r *testResource) GetLabels() map[string]string                  { return r.labels }
func (r *testResource) SetLabels(map[string]string)                   {}
func (r *testResource) GetAnnotations() map[string]string             { return nil }
func (r *testResource) SetAnnotations(map[string]string)              {}
func (r *testResource) GetFinalizers() []string                       { return nil }
func (r *testResource) SetFinalizers([]string)                        {}
func (r *testResource) GetOwnerReferences() []metav1.OwnerReference   { return nil }
func (r *testResource) SetOwnerReferences([]metav1.OwnerReference)    {}
func (r *testResource) GetManagedFields() []metav1.ManagedFieldsEntry { return nil }
func (r *testResource) SetManagedFields([]metav1.ManagedFieldsEntry)  {}

type testObjectKind struct {
	gvk schema.GroupVersionKind
}

func (o *testObjectKind) SetGroupVersionKind(gvk schema.GroupVersionKind) {
	o.gvk = gvk
}

func (o *testObjectKind) GroupVersionKind() schema.GroupVersionKind {
	return o.gvk
}

// Matches needs the labels of the resource's namespace, so the cache has not
// synced until the namespace informer has listed the namespaces too.
func TestCache_HasSyncedWaitsForNamespaces(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		testGVR: "IAMRoleSelectorList",
	}
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind)
	k8sClient := k8sfake.NewSimpleClientset()
	serveIAMRoleSelectors(k8sClient)
	release := make(chan struct{})
	k8sClient.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		<-release // a slow LIST of the namespaces
		return false, nil, nil
	})

	cache := NewCache(zapr.NewLogger(zap.NewNop()))
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	cache.Run(client, k8sClient, stopCh)

	require.Eventually(t, cache.informer.HasSynced, 5*time.Second, 10*time.Millisecond)
	require.False(t, cache.HasSynced(), "the namespaces have not been listed yet")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.False(t, cache.WaitForCacheSync(ctx), "WaitForCacheSync returns false when ctx is done first")

	close(release)
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, cache.WaitForCacheSync(ctx))
	require.True(t, cache.HasSynced())
}

// The informer delivers the selectors of its first LIST to the event handler
// asynchronously. The cache has not synced until the handler has stored them,
// or Matches would not find them.
func TestCache_HasSyncedWaitsForHandler(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		testGVR: "IAMRoleSelectorList",
	}
	selector := createSelector("prod-s3", ackv1alpha1.IAMRoleSelector{
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN:               "arn:aws:iam::123456789012:role/prod-s3-role",
			NamespaceSelector: ackv1alpha1.NamespaceSelector{Names: []string{"production"}},
		},
	})
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, selector)
	k8sClient := k8sfake.NewSimpleClientset()
	serveIAMRoleSelectors(k8sClient)

	cache := NewCache(zapr.NewLogger(zap.NewNop()))
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	cache.Lock() // the handler cannot store the selector until Unlock
	cache.Run(client, k8sClient, stopCh)

	require.Eventually(t, func() bool {
		return cache.informer.HasSynced() && cache.Namespaces.HasSynced()
	}, 5*time.Second, 10*time.Millisecond)
	require.False(t, cache.HasSynced(), "the handler has not stored the selector yet")

	cache.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, cache.WaitForCacheSync(ctx))
	require.Len(t, cache.ListSelectors(), 1)
}

// Without the IAMRoleSelector CRD there can be no selectors: the API server
// answers the LIST of IAMRoleSelectors with 404, and the cache syncs once the
// namespaces are listed, and matches no selectors. The informer keeps retrying
// its LIST, so when the CRD is installed later, the selectors are used without
// a restart.
func TestCache_CRDInstalledLater(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		testGVR: "IAMRoleSelectorList",
	}
	selector := createSelector("prod-s3", ackv1alpha1.IAMRoleSelector{
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN:               "arn:aws:iam::123456789012:role/prod-s3-role",
			NamespaceSelector: ackv1alpha1.NamespaceSelector{Names: []string{"production"}},
		},
	})
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, selector)
	var installed atomic.Bool
	notFound := apierrors.NewNotFound(testGVR.GroupResource(), "")
	client.PrependReactor("list", "iamroleselectors", func(k8stesting.Action) (bool, runtime.Object, error) {
		return !installed.Load(), nil, notFound
	})
	client.PrependWatchReactor("iamroleselectors", func(k8stesting.Action) (bool, watch.Interface, error) {
		return !installed.Load(), nil, notFound
	})
	k8sClient := k8sfake.NewSimpleClientset(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "production"},
	})

	cache := NewCache(zapr.NewLogger(zap.NewNop()))
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	cache.Run(client, k8sClient, stopCh)

	bucket := schema.GroupVersionKind{Group: "s3.services.k8s.aws", Version: "v1alpha1", Kind: "Bucket"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, cache.WaitForCacheSync(ctx))
	require.Eventually(t, func() bool { return len(client.Actions()) > 0 }, 5*time.Second, 10*time.Millisecond,
		"the informer tries to list IAMRoleSelectors")
	selectors, err := cache.GetMatchingSelectors("production", nil, bucket, nil)
	require.NoError(t, err)
	require.Empty(t, selectors)

	installed.Store(true)
	require.Eventually(t, func() bool {
		selectors, err := cache.GetMatchingSelectors("production", nil, bucket, nil)
		return err == nil && len(selectors) == 1
	}, 10*time.Second, 50*time.Millisecond, "the selector is used once the CRD is installed")
}

// serveIAMRoleSelectors makes the fake API server list IAMRoleSelectors in its
// discovery, as a cluster with the IAMRoleSelector CRD does.
func serveIAMRoleSelectors(c *k8sfake.Clientset) {
	c.Resources = append(c.Resources, &metav1.APIResourceList{
		GroupVersion: testGVR.GroupVersion().String(),
		APIResources: []metav1.APIResource{{Name: testGVR.Resource, Kind: "IAMRoleSelector"}},
	})
}

func TestCache_HandleDelete(t *testing.T) {
	newSelector := func(name string) *unstructured.Unstructured {
		return createSelector(name, ackv1alpha1.IAMRoleSelector{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       ackv1alpha1.IAMRoleSelectorSpec{ARN: "arn:aws:iam::123456789012:role/r"},
		})
	}
	tests := []struct {
		name       string
		deleted    interface{}
		wantCached bool
	}{
		{"selector deleted", newSelector("s"), false},
		{"selector tombstone", k8scache.DeletedFinalStateUnknown{Key: "s", Obj: newSelector("s")}, false},
		{"other selector tombstone", k8scache.DeletedFinalStateUnknown{Key: "o", Obj: newSelector("o")}, true},
		{"tombstone of unexpected type", k8scache.DeletedFinalStateUnknown{Key: "s", Obj: "s"}, true},
		{"unexpected type", 42, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCache(zapr.NewLogger(zap.NewNop()))
			c.handleAdd(newSelector("s"))
			_, ok := c.GetSelector("s")
			require.True(t, ok)

			require.NotPanics(t, func() { c.handleDelete(tt.deleted) })

			_, ok = c.GetSelector("s")
			require.Equal(t, tt.wantCached, ok)
		})
	}
}
