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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrlrtzap "sigs.k8s.io/controller-runtime/pkg/log/zap"

	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	"github.com/aws-controllers-k8s/runtime/pkg/runtime/iamroleselector"
)

// newAccessReviewClientSet returns a fake clientset holding one annotated
// namespace, whose SelfSubjectAccessReviews answer allowed[verb] for
// namespaces, or fail with reviewErr. It records the reviewed verbs.
func newAccessReviewClientSet(allowed map[string]bool, reviewErr error) (*k8sfake.Clientset, *[]string) {
	cs := k8sfake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "team-a",
		Annotations: map[string]string{"bookstore.services.k8s.aws/deletion-policy": "retain"},
	}})
	var reviewed []string
	cs.PrependReactor("create", "selfsubjectaccessreviews",
		func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
			attrs := review.Spec.ResourceAttributes
			reviewed = append(reviewed, attrs.Verb)
			if reviewErr != nil {
				return true, nil, reviewErr
			}
			out := review.DeepCopy()
			out.Status.Allowed = attrs.Resource == "namespaces" && attrs.Namespace == "" && allowed[attrs.Verb]
			return true, out, nil
		})
	return cs, &reviewed
}

func TestDeletionPolicyNamespaceCache(t *testing.T) {
	log := ctrlrtzap.New()
	irsEnabled := featuregate.FeatureGates{featuregate.IAMRoleSelector: {Enabled: true}}
	allowAll := map[string]bool{"list": true, "watch": true}

	tests := []struct {
		name        string
		cfg         ackcfg.Config
		namespaces  []string
		carmRunning bool
		allowed     map[string]bool
		reviewErr   error
		// want is "carm", "irs", "dedicated" or "none"
		want         string
		wantReviewed []string
	}{
		{
			name:         "CARM running: reuse the CARM namespace cache",
			cfg:          ackcfg.Config{EnableCARM: true},
			carmRunning:  true,
			want:         "carm",
			wantReviewed: nil,
		},
		{
			name:         "IAMRoleSelector enabled: reuse its namespace cache",
			cfg:          ackcfg.Config{FeatureGates: irsEnabled},
			namespaces:   []string{"team-a"},
			want:         "irs",
			wantReviewed: nil,
		},
		{
			name:         "single --watch-namespace: no cache, no access review",
			namespaces:   []string{"team-a"},
			allowed:      allowAll,
			want:         "none",
			wantReviewed: nil,
		},
		{
			name:         "CARM enabled but single --watch-namespace: no cache",
			cfg:          ackcfg.Config{EnableCARM: true},
			namespaces:   []string{"team-a"},
			allowed:      allowAll,
			want:         "none",
			wantReviewed: nil,
		},
		{
			name:         "all namespaces, list/watch allowed: dedicated cache",
			allowed:      allowAll,
			want:         "dedicated",
			wantReviewed: []string{"list", "watch"},
		},
		{
			name:         "several namespaces, list/watch allowed: dedicated cache",
			namespaces:   []string{"team-a", "team-b"},
			allowed:      allowAll,
			want:         "dedicated",
			wantReviewed: []string{"list", "watch"},
		},
		{
			name:         "list denied: no cache",
			allowed:      map[string]bool{"watch": true},
			want:         "none",
			wantReviewed: []string{"list"},
		},
		{
			name:         "watch denied: no cache",
			allowed:      map[string]bool{"list": true},
			want:         "none",
			wantReviewed: []string{"list", "watch"},
		},
		{
			name:         "access review fails: no cache",
			reviewErr:    errors.New("selfsubjectaccessreviews is forbidden"),
			want:         "none",
			wantReviewed: []string{"list"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs, reviewed := newAccessReviewClientSet(tt.allowed, tt.reviewErr)
			carmCache := ackrtcache.New(log, ackrtcache.Config{}, featuregate.FeatureGates{})
			irsCache := iamroleselector.NewCache(log)
			sc := &serviceController{log: log}

			got := sc.deletionPolicyNamespaceCache(tt.cfg, tt.namespaces, tt.carmRunning, carmCache, irsCache, cs)

			assert.Equal(t, tt.wantReviewed, *reviewed)
			switch tt.want {
			case "carm":
				assert.Same(t, carmCache.Namespaces, got)
			case "irs":
				assert.Same(t, irsCache.Namespaces, got)
			case "none":
				assert.Nil(t, got)
			case "dedicated":
				require.NotNil(t, got)
				assert.NotSame(t, carmCache.Namespaces, got,
					"the CARM namespace cache must not be populated with CARM off")
				assert.NotSame(t, irsCache.Namespaces, got)
				require.Eventually(t, got.HasSynced, 5*time.Second, 10*time.Millisecond)
				policy, known := got.LookupDeletionPolicy("team-a", "bookstore")
				assert.True(t, known)
				assert.Equal(t, "retain", policy)
				// CARM annotations stay off: the CARM cache was not started
				assert.False(t, carmCache.Namespaces.HasSynced())
			}
		})
	}
}
