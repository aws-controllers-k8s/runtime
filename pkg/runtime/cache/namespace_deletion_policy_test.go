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

package cache_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlrtzap "sigs.k8s.io/controller-runtime/pkg/log/zap"

	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
)

func TestNamespaceCache_LookupDeletionPolicy(t *testing.T) {
	log := ctrlrtzap.New()

	t.Run("nil cache does not know any namespace", func(t *testing.T) {
		var c *ackrtcache.NamespaceCache
		_, known := c.LookupDeletionPolicy("retain-ns", "s3")
		assert.False(t, known)
	})

	t.Run("cache that was not started does not know any namespace", func(t *testing.T) {
		c := ackrtcache.NewNamespaceCache(log, nil, nil)
		assert.False(t, c.HasSynced())
		_, known := c.LookupDeletionPolicy("retain-ns", "s3")
		assert.False(t, known)
	})

	t.Run("running cache", func(t *testing.T) {
		clientSet := k8sfake.NewSimpleClientset(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:        "retain-ns",
				Annotations: map[string]string{"s3.services.k8s.aws/deletion-policy": "retain"},
			}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "plain-ns"}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:        "kube-system",
				Annotations: map[string]string{"s3.services.k8s.aws/deletion-policy": "retain"},
			}},
		)
		c := ackrtcache.NewNamespaceCache(log, nil, []string{"kube-system"})
		stopCh := make(chan struct{})
		t.Cleanup(func() { close(stopCh) })
		c.Run(clientSet, stopCh)
		require.Eventually(t, c.HasSynced, 5*time.Second, 10*time.Millisecond)

		policy, known := c.LookupDeletionPolicy("retain-ns", "s3")
		assert.True(t, known)
		assert.Equal(t, "retain", policy)

		policy, known = c.LookupDeletionPolicy("retain-ns", "rds")
		assert.True(t, known, "the namespace is cached, it just has no rds annotation")
		assert.Empty(t, policy)

		policy, known = c.LookupDeletionPolicy("plain-ns", "s3")
		assert.True(t, known)
		assert.Empty(t, policy)

		_, known = c.LookupDeletionPolicy("kube-system", "s3")
		assert.False(t, known, "ignored namespaces are not cached")

		_, known = c.LookupDeletionPolicy("does-not-exist", "s3")
		assert.False(t, known)
	})
}
