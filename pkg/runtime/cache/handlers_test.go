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

package cache

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	k8scache "k8s.io/client-go/tools/cache"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
)

func tombstone(key string, obj interface{}) k8scache.DeletedFinalStateUnknown {
	return k8scache.DeletedFinalStateUnknown{Key: key, Obj: obj}
}

// The informer delivers a tombstone to DeleteFunc when it misses a deletion
// and finds it on a relist.
func TestCARMMap_HandleDelete(t *testing.T) {
	carmConfigMap := func(name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ackSystemNamespace},
			Data:       map[string]string{"111111111111": "arn:aws:iam::111111111111:role/r"},
		}
	}
	tests := []struct {
		name      string
		mapName   string
		deleted   interface{}
		wantValue bool
	}{
		{"account map deleted", ACKRoleAccountMap, carmConfigMap(ACKRoleAccountMap), false},
		{"account map tombstone", ACKRoleAccountMap, tombstone("ack-system/"+ACKRoleAccountMap, carmConfigMap(ACKRoleAccountMap)), false},
		{"team map tombstone", ACKRoleTeamMap, tombstone("ack-system/"+ACKRoleTeamMap, carmConfigMap(ACKRoleTeamMap)), false},
		{"other configmap tombstone", ACKRoleAccountMap, tombstone("ack-system/other", carmConfigMap("other")), true},
		{"tombstone of unexpected type", ACKRoleAccountMap, tombstone("ack-system/x", &corev1.Secret{}), true},
		{"unexpected type", ACKRoleAccountMap, "not a configmap", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCARMMapCache(logr.Discard())
			c.handleAdd(tt.mapName, carmConfigMap(tt.mapName))
			_, err := c.GetValue("111111111111")
			require.NoError(t, err)

			require.NotPanics(t, func() { c.handleDelete(tt.mapName, tt.deleted) })

			_, err = c.GetValue("111111111111")
			if tt.wantValue {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrCARMConfigMapNotFound)
			}
		})
	}
}

func TestNamespaceCache_HandleDelete(t *testing.T) {
	newNS := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{ackv1alpha1.AnnotationDefaultRegion: "us-west-2"},
		}}
	}
	tests := []struct {
		name       string
		deleted    interface{}
		wantCached bool
	}{
		{"namespace deleted", newNS("prod"), false},
		{"namespace tombstone", tombstone("prod", newNS("prod")), false},
		{"other namespace tombstone", tombstone("dev", newNS("dev")), true},
		{"tombstone of unexpected type", tombstone("prod", &corev1.ConfigMap{}), true},
		{"unexpected type", 42, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewNamespaceCache(logr.Discard(), nil, nil)
			c.handleAddOrUpdate(newNS("prod"), "created namespace")

			require.NotPanics(t, func() { c.handleDelete(tt.deleted) })

			_, ok := c.GetDefaultRegion("prod")
			require.Equal(t, tt.wantCached, ok)
		})
	}
}

// watchRecorder makes the fake clientset return a new watcher for each watch,
// and records them.
type watchRecorder struct {
	mu       sync.Mutex
	watchers []*watch.FakeWatcher
}

func (r *watchRecorder) react(k8stesting.Action) (bool, watch.Interface, error) {
	w := watch.NewFake()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watchers = append(r.watchers, w)
	return true, w, nil
}

func (r *watchRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.watchers)
}

func (r *watchRecorder) allStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.watchers {
		if !w.IsStopped() {
			return false
		}
	}
	return true
}

func TestCaches_Stop(t *testing.T) {
	gates, err := featuregate.GetFeatureGatesWithOverrides(map[string]bool{featuregate.TeamLevelCARM: true})
	require.NoError(t, err)
	tests := []struct {
		name string
		stop func(c Caches)
	}{
		{"stop", func(c Caches) { c.Stop() }},
		{"stop twice", func(c Caches) { c.Stop(); c.Stop() }},
		{"stop a copy", func(c Caches) { cp := c; cp.Stop() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := k8sfake.NewSimpleClientset()
			rec := &watchRecorder{}
			client.PrependWatchReactor("*", rec.react)

			c := New(logr.Discard(), Config{}, gates)
			c.Run(client)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.True(t, c.WaitForCachesToSync(ctx))
			// One watch for the namespaces, and one for each CARM configmap.
			require.Eventually(t, func() bool { return rec.count() == 3 }, 5*time.Second, 10*time.Millisecond)
			require.False(t, rec.allStopped())

			require.NotPanics(t, func() { tt.stop(c) })

			require.Eventually(t, rec.allStopped, 5*time.Second, 10*time.Millisecond)
		})
	}
}

func TestCaches_StopNotRun(t *testing.T) {
	tests := []struct {
		name   string
		caches Caches
	}{
		{"zero value", Caches{}},
		{"created by New", New(logr.Discard(), Config{}, featuregate.GetDefaultFeatureGates())},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				tt.caches.Stop()
				tt.caches.Stop()
			})
		})
	}
}
