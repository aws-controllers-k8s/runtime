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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8srt "k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlrt "sigs.k8s.io/controller-runtime"
	ctrlrtzap "sigs.k8s.io/controller-runtime/pkg/log/zap"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	"github.com/aws-controllers-k8s/runtime/pkg/runtime/iamroleselector"
)

const (
	teamRole    = "arn:aws:iam::222222222222:role/team-a"
	accountRole = "arn:aws:iam::333333333333:role/ack"
)

// carmSetup is the namespace of the Book and the CARM configmaps.
type carmSetup struct {
	gates       []string
	annotations map[string]string
	accounts    map[string]string
	teams       map[string]string
}

// options returns the env options for a reconciler that uses caches filled
// from s.
func (s carmSetup) options(t *testing.T) []envOption {
	t.Helper()
	gates := featuregate.FeatureGates{}
	for _, g := range s.gates {
		gates[g] = featuregate.Feature{Enabled: true}
	}
	objs := []k8srt.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bookNamespace, Annotations: s.annotations}}}
	for name, data := range map[string]map[string]string{ackrtcache.ACKRoleAccountMap: s.accounts, ackrtcache.ACKRoleTeamMap: s.teams} {
		if data != nil {
			objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ack-system"}, Data: data})
		}
	}
	caches := ackrtcache.New(ctrlrtzap.New(ctrlrtzap.UseDevMode(true)), ackrtcache.Config{}, gates)
	caches.Run(k8sfake.NewSimpleClientset(objs...))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.True(t, caches.WaitForCachesToSync(ctx))
	require.Eventually(t, func() bool {
		if len(s.annotations) > 0 && caches.Namespaces.GetLabels(bookNamespace) == nil {
			_, ok := caches.Namespaces.GetDefaultRegion(bookNamespace)
			_, ok2 := caches.Namespaces.GetOwnerAccountID(bookNamespace)
			_, ok3 := caches.Namespaces.GetTeamID(bookNamespace)
			_, ok4 := caches.Namespaces.GetEndpointURL(bookNamespace)
			_, ok5 := caches.Namespaces.GetDeletionPolicy(bookNamespace, "bookstore")
			if !(ok || ok2 || ok3 || ok4 || ok5) {
				return false
			}
		}
		for k := range s.accounts {
			if _, err := caches.Accounts.GetValue(k); err != nil {
				return false
			}
		}
		for k := range s.teams {
			if _, err := caches.Teams.GetValue(k); err != nil {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond)
	return []envOption{withFeatureGates(s.gates...), withConfig(func(c *ackcfg.Config) { c.EnableCARM = true }), withCaches(caches)}
}

func TestReconcile_CARM(t *testing.T) {
	unavailable := func(t *testing.T, env *testEnv) {
		synced := ackcondition.Synced(env.stored())
		require.NotNil(t, synced)
		assert.Equal(t, corev1.ConditionFalse, synced.Status)
		assert.Equal(t, ackcondition.UnavailableIAMRoleMessage, *synced.Message)
		assert.Empty(t, env.rmf.managerFor)
	}
	managerFor := func(account, role string) func(*testing.T, *testEnv) {
		return func(t *testing.T, env *testEnv) {
			require.Len(t, env.rmf.managerFor, 1)
			assert.Equal(t, managerForCall{
				account: ackv1alpha1.AWSAccountID(account),
				region:  "us-west-2",
				role:    ackv1alpha1.AWSResourceName(role),
			}, env.rmf.managerFor[0])
		}
	}
	for _, tc := range []struct {
		name  string
		setup carmSetup
		cr    *fakeResource
		want  reconcileCase
	}{
		{
			name: "a team ID maps to the team's role",
			setup: carmSetup{
				gates:       []string{featuregate.TeamLevelCARM},
				annotations: map[string]string{ackv1alpha1.AnnotationTeamID: "team-a"},
				teams:       map[string]string{"team-a": teamRole},
			},
			want: reconcileCase{wantResult: resynced, check: managerFor("222222222222", teamRole)},
		},
		{
			name: "a team without a role is requeued",
			setup: carmSetup{
				gates:       []string{featuregate.TeamLevelCARM},
				annotations: map[string]string{ackv1alpha1.AnnotationTeamID: "team-a"},
				teams:       map[string]string{"team-b": teamRole},
			},
			want: reconcileCase{wantResult: ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, check: unavailable},
		},
		{
			name: "a team role that is not an ARN is an error",
			setup: carmSetup{
				gates:       []string{featuregate.TeamLevelCARM},
				annotations: map[string]string{ackv1alpha1.AnnotationTeamID: "team-a"},
				teams:       map[string]string{"team-a": "not-an-arn"},
			},
			want: reconcileCase{wantErr: `parsing role ARN "not-an-arn" from "ack-role-team-map" configmap`},
		},
		{
			name: "an owner account maps to the account's role",
			setup: carmSetup{
				annotations: map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
				accounts:    map[string]string{"333333333333": accountRole},
			},
			want: reconcileCase{wantResult: resynced, check: managerFor("333333333333", accountRole)},
		},
		{
			name: "an account without a role is requeued",
			setup: carmSetup{
				annotations: map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
				accounts:    map[string]string{"444444444444": accountRole},
			},
			want: reconcileCase{wantResult: ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, check: unavailable},
		},
		{
			name: "an account role that is not an ARN is an error",
			setup: carmSetup{
				annotations: map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
				accounts:    map[string]string{"333333333333": "not-an-arn"},
			},
			want: reconcileCase{
				wantErr:        `parsing role ARN "not-an-arn" from "ack-role-account-map" configmap`,
				wantConditions: recoverable,
			},
		},
		{
			name: "a service-level role is preferred",
			setup: carmSetup{
				gates:       []string{featuregate.ServiceLevelCARM},
				annotations: map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
				accounts: map[string]string{
					"333333333333":           "arn:aws:iam::333333333333:role/other",
					"bookstore.333333333333": accountRole,
				},
			},
			want: reconcileCase{wantResult: resynced, check: managerFor("333333333333", accountRole)},
		},
		{
			name: "the account-level role is used without a service-level one",
			setup: carmSetup{
				gates:       []string{featuregate.ServiceLevelCARM},
				annotations: map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
				accounts:    map[string]string{"333333333333": accountRole},
			},
			want: reconcileCase{wantResult: resynced, check: managerFor("333333333333", accountRole)},
		},
		{
			name: "a resource in another account than the role's reports the drift",
			setup: carmSetup{
				gates:       []string{featuregate.TeamLevelCARM},
				annotations: map[string]string{ackv1alpha1.AnnotationTeamID: "team-a"},
				teams:       map[string]string{"team-a": teamRole},
			},
			cr: newBook(managed(), withOwnerAccount("111111111111")),
			want: reconcileCase{
				wantErr:        "Resource already exists in account 111111111111, but the role used for reconciliation is in account 222222222222. ",
				wantAWS:        []string{},
				wantConditions: recoverable,
			},
		},
		{
			name: "the namespace's default region is used for a new resource",
			setup: carmSetup{
				annotations: map[string]string{ackv1alpha1.AnnotationDefaultRegion: "ap-south-1"},
			},
			want: reconcileCase{wantResult: resynced, check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, ackv1alpha1.AWSRegion("ap-south-1"), env.rmf.managerFor[0].region)
			}},
		},
		{
			name: "the namespace's endpoint URL is used",
			setup: carmSetup{
				annotations: map[string]string{ackv1alpha1.AnnotationEndpointURL: "https://bookstore.example.com"},
			},
			want: reconcileCase{wantResult: resynced, check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, []string{"https://bookstore.example.com"}, env.sc.endpoints)
			}},
		},
		{
			name: "the namespace's deletion policy for the service is used",
			setup: carmSetup{
				annotations: map[string]string{"bookstore." + ackv1alpha1.AnnotationDeletionPolicy: "delete"},
			},
			cr: newBook(managed(), beingDeleted(), withARN(bookARN)),
			want: reconcileCase{wantAWS: []string{"ReadOne", "Delete"}, check: func(t *testing.T, env *testEnv) {
				assert.Nil(t, env.stored())
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := tc.cr
			if cr == nil {
				cr = newBook(managed(), withARN(bookARN))
			}
			c := tc.want
			c.name = tc.name
			c.cr = cr
			c.rm = &fakeRM{readOne: readOneReturns()}
			c.opts = append(tc.setup.options(t), c.opts...)
			runReconcileCases(t, []reconcileCase{c})
		})
	}
}

// The namespace settings come from the IAMRoleSelector cache when the CARM
// cache does not have them.
func TestNamespaceValue_FallsBackToTheIAMRoleSelectorCache(t *testing.T) {
	irs := runIRSCacheWithNamespace(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        bookNamespace,
		Annotations: map[string]string{ackv1alpha1.AnnotationDefaultRegion: "ap-south-1"},
	}})
	require.Eventually(t, func() bool {
		_, ok := irs.Namespaces.GetDefaultRegion(bookNamespace)
		return ok
	}, 10*time.Second, 10*time.Millisecond)
	env := newEnv(t, withIRSCache(irs))
	assert.Equal(t, ackv1alpha1.AWSRegion("ap-south-1"), env.r.targetRegion(newBook()))
}

func TestGetRoleARN_UnknownCache(t *testing.T) {
	env := newEnv(t)
	_, err := env.r.getRoleARN("team-a", "no-such-map")
	require.EqualError(t, err, "invalid cache name: no-such-map")
}

func TestHandleCacheError(t *testing.T) {
	env := newEnv(t, withCR(newBook()))
	result, err := env.r.handleCacheError(context.Background(), ackerr.NotFound, env.stored())
	require.NoError(t, err)
	assert.Equal(t, ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, result)
	assert.Equal(t, ackerr.NotFound.Error(), *ackcondition.Synced(env.stored()).Reason)
}

func TestAccountFromRoleARN(t *testing.T) {
	acctID, err := accountFromRoleARN("arn:aws:iam::111122223333:role/ack", `"ack-role-account-map" configmap`)
	require.NoError(t, err)
	assert.Equal(t, ackv1alpha1.AWSAccountID("111122223333"), acctID)

	_, err = accountFromRoleARN("not-an-arn", `"ack-role-account-map" configmap`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `parsing role ARN "not-an-arn" from "ack-role-account-map" configmap`)
}

func TestMatchIAMRoleSelector(t *testing.T) {
	selector := func(name string) *ackv1alpha1.IAMRoleSelector {
		return &ackv1alpha1.IAMRoleSelector{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: ackv1alpha1.IAMRoleSelectorSpec{
				ARN:               "arn:aws:iam::222222222222:role/" + name,
				NamespaceSelector: ackv1alpha1.NamespaceSelector{Names: []string{bookNamespace}},
			},
		}
	}
	t.Run("a cache that has not started", func(t *testing.T) {
		env := newEnv(t)
		_, err := env.r.matchIAMRoleSelector(newBook())
		require.ErrorContains(t, err, "checking for matching IAMRoleSelectors")
	})
	for _, tc := range []struct {
		name      string
		selectors []*ackv1alpha1.IAMRoleSelector
		want      string
		wantErr   string
	}{
		{name: "no match"},
		{name: "one match", selectors: []*ackv1alpha1.IAMRoleSelector{selector("a")}, want: "a"},
		{name: "two matches", selectors: []*ackv1alpha1.IAMRoleSelector{selector("a"), selector("b")}, wantErr: "cannot determine which IAMRoleSelector to use. Conflicting IAMRoleSelectors: [a, b]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, withIRSCache(runIRSCache(t, tc.selectors...)))

			got, err := env.r.matchIAMRoleSelector(newBook())

			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.want == "" {
				assert.Nil(t, got)
				return
			}
			assert.Equal(t, tc.want, got.Name)
		})
	}
}

func TestReconcile_IAMRoleSelectorErrors(t *testing.T) {
	selector := func(name, arn string) *ackv1alpha1.IAMRoleSelector {
		return &ackv1alpha1.IAMRoleSelector{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: ackv1alpha1.IAMRoleSelectorSpec{
				ARN:               arn,
				NamespaceSelector: ackv1alpha1.NamespaceSelector{Names: []string{bookNamespace}},
			},
		}
	}
	for _, tc := range []struct {
		name      string
		selectors []*ackv1alpha1.IAMRoleSelector
		wantErr   string
	}{
		{name: "two matching selectors", selectors: []*ackv1alpha1.IAMRoleSelector{selector("a", "arn:aws:iam::2:role/a"), selector("b", "arn:aws:iam::2:role/b")}, wantErr: "cannot determine which IAMRoleSelector to use. Conflicting IAMRoleSelectors: [a, b]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, withCR(newBook()), withFeatureGates(featuregate.IAMRoleSelector), withIRSCache(runIRSCache(t, tc.selectors...)))

			_, err := env.reconcile(context.Background())

			require.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, env.rmf.managerFor)
			c := ackcondition.Recoverable(env.stored())
			require.NotNil(t, c)
			assert.Equal(t, tc.wantErr, *c.Message)
		})
	}
}

func TestReconcile_IAMRoleSelectorCache(t *testing.T) {
	const teamRole = "arn:aws:iam::222222222222:role/team-a"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        bookNamespace,
		Annotations: map[string]string{ackv1alpha1.AnnotationDefaultRegion: "eu-central-1"},
	}}
	team := &ackv1alpha1.IAMRoleSelector{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a"},
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN:               teamRole,
			NamespaceSelector: ackv1alpha1.NamespaceSelector{Names: []string{bookNamespace}},
		},
	}
	newIRSEnv := func(t *testing.T, server irsServer) (*testEnv, *iamroleselector.Cache) {
		cache := server.start(t)
		rm := &fakeRM{readOne: readOneSequence(ackerr.NotFound)}
		return newEnv(t, withCR(newBook()), withManager(rm), withFeatureGates(featuregate.IAMRoleSelector), withIRSCache(cache)), cache
	}

	t.Run("a reconcile before the cache syncs waits instead of using the controller's role", func(t *testing.T) {
		release := make(chan struct{})
		env, cache := newIRSEnv(t, irsServer{ns: ns, selectors: []*ackv1alpha1.IAMRoleSelector{team}, release: release})

		result, err := env.reconcile(context.Background())
		require.NoError(t, err)
		assert.Equal(t, ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, result)
		assert.Empty(t, env.rmf.managerFor)
		assert.Empty(t, env.rm.awsCalls())
		assert.Zero(t, env.countWrites("status"))

		close(release)
		waitForIRSCache(t, cache, 1)
		_, err = env.reconcile(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []managerForCall{{"222222222222", "eu-central-1", teamRole}}, env.rmf.managerFor)
		assert.Equal(t, 1, env.rm.count("Create"))
	})

	t.Run("without the CRD the controller's role is used", func(t *testing.T) {
		env, cache := newIRSEnv(t, irsServer{ns: ns, noCRD: true})
		waitForIRSCache(t, cache, 0)

		_, err := env.reconcile(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []managerForCall{{"111111111111", "eu-central-1", ""}}, env.rmf.managerFor)
		assert.Equal(t, 1, env.rm.count("Create"))
	})
}
