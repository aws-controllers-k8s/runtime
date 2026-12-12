package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8srt "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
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

var irsGVR = schema.GroupVersionResource{Group: "services.k8s.aws", Version: "v1alpha1", Resource: "iamroleselectors"}

func probeNS(ann, labels map[string]string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bookNamespace, Annotations: ann, Labels: labels}}
}

// probeCARM runs CARM caches on a fake clientset it returns.
func probeCARM(t *testing.T, gates []string, ns *corev1.Namespace, cms map[string]map[string]string) (ackrtcache.Caches, *k8sfake.Clientset) {
	t.Helper()
	fg := featuregate.FeatureGates{}
	for _, g := range gates {
		fg[g] = featuregate.Feature{Enabled: true}
	}
	var objs []k8srt.Object
	if ns != nil {
		objs = append(objs, ns)
	}
	for name, data := range cms {
		objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ack-system"}, Data: data})
	}
	cs := k8sfake.NewSimpleClientset(objs...)
	caches := ackrtcache.New(ctrlrtzap.New(ctrlrtzap.UseDevMode(true)), ackrtcache.Config{}, fg)
	caches.Run(cs)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.True(t, caches.WaitForCachesToSync(ctx))
	return caches, cs
}

func carmOpts(caches ackrtcache.Caches, enable bool, gates ...string) []envOption {
	return []envOption{withFeatureGates(gates...), withConfig(func(c *ackcfg.Config) { c.EnableCARM = enable }), withCaches(caches)}
}

func selectorObj(t *testing.T, sel *ackv1alpha1.IAMRoleSelector) *unstructured.Unstructured {
	obj, err := k8srt.DefaultUnstructuredConverter.ToUnstructured(sel)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: obj}
	u.SetAPIVersion("services.k8s.aws/v1alpha1")
	u.SetKind("IAMRoleSelector")
	return u
}

// probeIRS runs a synced IAMRoleSelector cache and returns its clients.
func probeIRS(t *testing.T, ns *corev1.Namespace, sels ...*ackv1alpha1.IAMRoleSelector) (*iamroleselector.Cache, *dynamicfake.FakeDynamicClient, *k8sfake.Clientset) {
	t.Helper()
	var objs []k8srt.Object
	for _, s := range sels {
		objs = append(objs, selectorObj(t, s))
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(k8srt.NewScheme(), map[schema.GroupVersionResource]string{irsGVR: "IAMRoleSelectorList"}, objs...)
	if ns == nil {
		ns = probeNS(nil, nil)
	}
	nsClient := k8sfake.NewSimpleClientset(ns)
	nsClient.Resources = []*metav1.APIResourceList{{
		GroupVersion: irsGVR.GroupVersion().String(),
		APIResources: []metav1.APIResource{{Name: irsGVR.Resource, Kind: "IAMRoleSelector"}},
	}}
	cache := iamroleselector.NewCache(ctrlrtzap.New(ctrlrtzap.UseDevMode(true)))
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	cache.Run(dyn, nsClient, stop)
	waitForIRSCache(t, cache, len(sels))
	return cache, dyn, nsClient
}

func nsSelector(name, arn string, names []string, nsLabels, resLabels map[string]string) *ackv1alpha1.IAMRoleSelector {
	return &ackv1alpha1.IAMRoleSelector{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: "1"},
		Spec: ackv1alpha1.IAMRoleSelectorSpec{
			ARN:                   arn,
			NamespaceSelector:     ackv1alpha1.NamespaceSelector{Names: names, LabelSelector: ackv1alpha1.LabelSelector{MatchLabels: nsLabels}},
			ResourceLabelSelector: ackv1alpha1.LabelSelector{MatchLabels: resLabels},
		},
	}
}

const selRole = "arn:aws:iam::222222222222:role/sel"

// A resource in another account with no role waits for one instead of using the controller's.
func TestCARM_ForeignAccountWithoutRoleWaitsForRole(t *testing.T) {
	cr := newBook(managed(), withARN(bookARN), withOwnerAccount("333333333333"), withRegion("us-west-2"))
	env := newEnv(t, withCR(cr), withManager(&fakeRM{readOne: readOneReturns()}))
	_, err := env.reconcile(context.Background())
	for _, c := range env.rmf.managerFor {
		assert.False(t, c.account == "333333333333" && c.role == "",
			"manager built for account %s with the controller's own credentials (err=%v)", c.account, err)
	}
}

// A GitOps teardown that removes the selector first must not orphan the resource.
func TestCARM_SelectorRemovedBeforeDeletionKeepsFinalizer(t *testing.T) {
	cache, dyn, _ := probeIRS(t, nil, nsSelector("sel", selRole, []string{bookNamespace}, nil, nil))
	require.NoError(t, dyn.Resource(irsGVR).Delete(context.Background(), "sel", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { return len(cache.ListSelectors()) == 0 }, 10*time.Second, 10*time.Millisecond)

	cr := newBook(managed(), beingDeleted(), withARN(bookARN), withOwnerAccount("222222222222"), withRegion("us-west-2"))
	env := newEnv(t, withCR(cr), withManager(&fakeRM{}), withFeatureGates(featuregate.IAMRoleSelector), withIRSCache(cache),
		withConfig(func(c *ackcfg.Config) { c.DeletionPolicy = ackv1alpha1.DeletionPolicyDelete }))
	_, _ = env.reconcile(context.Background())
	assert.NotNil(t, env.stored(), "finalizer removed although the resource in 222222222222 was never looked up there; managerFor=%v", env.rmf.managerFor)
}

// With the IAMRoleSelector gate, CARM settings are ignored: a selector's role, else the controller's.
func TestCARM_SelectorModeIgnoresCARM(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selectors []*ackv1alpha1.IAMRoleSelector
		want      managerForCall
	}{
		{name: "matching selector", selectors: []*ackv1alpha1.IAMRoleSelector{nsSelector("sel", selRole, []string{bookNamespace}, nil, nil)},
			want: managerForCall{"222222222222", "us-west-2", selRole}},
		{name: "no matching selector uses the controller's role", want: managerForCall{"111111111111", "us-west-2", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := probeNS(map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333", ackv1alpha1.AnnotationTeamID: "t"}, nil)
			caches, _ := probeCARM(t, []string{featuregate.TeamLevelCARM}, ns, map[string]map[string]string{
				ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}, ackrtcache.ACKRoleTeamMap: {"t": teamRole}})
			require.Eventually(t, func() bool { _, ok := caches.Namespaces.GetOwnerAccountID(bookNamespace); return ok }, 5*time.Second, 10*time.Millisecond)
			irs, _, _ := probeIRS(t, ns, tc.selectors...)

			env := newEnv(t, append(carmOpts(caches, false, featuregate.IAMRoleSelector, featuregate.TeamLevelCARM),
				withCR(newBook()), withManager(&fakeRM{readOne: readOneSequence(ackerr.NotFound)}), withIRSCache(irs))...)
			_, err := env.reconcile(context.Background())

			require.NoError(t, err)
			assert.Equal(t, []managerForCall{tc.want}, env.rmf.managerFor)
		})
	}
}

// Multiple matching selectors and an unparsable role are reported on the CR.
func TestCARM_MultipleSelectorsAreReported(t *testing.T) {
	irs, _, _ := probeIRS(t, nil,
		nsSelector("a", "arn:aws:iam::222222222222:role/a", []string{bookNamespace}, nil, nil),
		nsSelector("b", "arn:aws:iam::222222222222:role/b", []string{bookNamespace}, nil, nil))
	env := newEnv(t, withCR(newBook()), withFeatureGates(featuregate.IAMRoleSelector), withIRSCache(irs))
	_, err := env.reconcile(context.Background())
	require.Error(t, err)
	assert.NotZero(t, env.countWrites("status"), "no condition explains %q", err)
}

func TestCARM_UnparsableRoleIsReported(t *testing.T) {
	ns := probeNS(map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"}, nil)
	caches, _ := probeCARM(t, nil, ns, map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": "not-an-arn"}})
	require.Eventually(t, func() bool { _, ok := caches.Namespaces.GetOwnerAccountID(bookNamespace); return ok }, 5*time.Second, 10*time.Millisecond)
	env := newEnv(t, append(carmOpts(caches, true), withCR(newBook()))...)
	_, err := env.reconcile(context.Background())
	require.Error(t, err)
	assert.NotZero(t, env.countWrites("status"), "no condition explains %q", err)
}

// A region annotation edited before deletion does not block the delete.
func TestCARM_RegionDriftDoesNotBlockDeletion(t *testing.T) {
	cr := newBook(managed(), beingDeleted(), withARN(bookARN), withRegion("us-west-2"),
		withAnnotations(ackv1alpha1.AnnotationRegion, "eu-west-1"))
	env := newEnv(t, withCR(cr), withManager(&fakeRM{readOne: readOneReturns()}),
		withConfig(func(c *ackcfg.Config) { c.DeletionPolicy = ackv1alpha1.DeletionPolicyDelete }))
	_, err := env.reconcile(context.Background())
	assert.NoError(t, err)
	assert.Contains(t, env.rm.awsCalls(), "Delete")
}

// A CR seen before its Namespace waits instead of using the controller's account.
func TestCARM_NamespaceCacheMissWaits(t *testing.T) {
	caches, cs := probeCARM(t, nil, nil, map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}})
	env := newEnv(t, append(carmOpts(caches, true), withCR(newBook()), withManager(&fakeRM{readOne: readOneSequence(ackerr.NotFound)}))...)
	_, _ = env.reconcile(context.Background())
	_, err := cs.CoreV1().Namespaces().Create(context.Background(),
		probeNS(map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"}, nil), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, env.rm.count("Create"), "created with %v before the namespace's owner account was known", env.rmf.managerFor)
}

// The controller's own account needs no CARM entry.
func TestCARM_OwnAccountNeedsNoCARMEntry(t *testing.T) {
	ns := probeNS(map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "111111111111"}, nil)
	caches, _ := probeCARM(t, nil, ns, nil)
	require.Eventually(t, func() bool { _, ok := caches.Namespaces.GetOwnerAccountID(bookNamespace); return ok }, 5*time.Second, 10*time.Millisecond)
	env := newEnv(t, append(carmOpts(caches, true), withCR(newBook()), withManager(&fakeRM{readOne: readOneSequence(ackerr.NotFound)}))...)
	result, _ := env.reconcile(context.Background())
	assert.NotEqual(t, ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, result)
}

// An unavailable role replaces the conditions of earlier reconciles.
func TestCARM_UnavailableRoleClearsStaleConditions(t *testing.T) {
	ns := probeNS(map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"}, nil)
	caches, _ := probeCARM(t, nil, ns, map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {}})
	require.Eventually(t, func() bool { _, ok := caches.Namespaces.GetOwnerAccountID(bookNamespace); return ok }, 5*time.Second, 10*time.Millisecond)
	msg := "old"
	cr := newBook(managed(), withARN(bookARN), withConditions(
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeIAMRoleSelected, Status: corev1.ConditionTrue, Message: &msg},
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeRecoverable, Status: corev1.ConditionTrue, Message: &msg},
	))
	env := newEnv(t, append(carmOpts(caches, true), withCR(cr))...)
	_, _ = env.reconcile(context.Background())
	st := conditionStatuses(env.stored())
	assert.NotContains(t, st, string(ackv1alpha1.ConditionTypeIAMRoleSelected))
	assert.NotContains(t, st, string(ackv1alpha1.ConditionTypeRecoverable))
}

func TestCARM_Matrix(t *testing.T) {
	type tc struct {
		name     string
		gates    []string
		enable   bool
		ann      map[string]string
		cms      map[string]map[string]string
		cr       *fakeResource
		wantMF   []managerForCall
		wantRes  *ctrlrt.Result
		wantErr  string
		wantCond map[string]string
	}
	unavail := ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}
	cases := []tc{
		{name: "team wins over owner account", gates: []string{featuregate.TeamLevelCARM}, enable: true,
			ann:    map[string]string{ackv1alpha1.AnnotationTeamID: "team-a", ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:    map[string]map[string]string{ackrtcache.ACKRoleTeamMap: {"team-a": teamRole}, ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}},
			wantMF: []managerForCall{{"222222222222", "us-west-2", teamRole}}},
		{name: "team gate off falls back to account", enable: true,
			ann:    map[string]string{ackv1alpha1.AnnotationTeamID: "team-a", ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:    map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}},
			wantMF: []managerForCall{{"333333333333", "us-west-2", accountRole}}},
		{name: "team works even with EnableCARM=false (if caches run)", gates: []string{featuregate.TeamLevelCARM}, enable: false,
			ann:    map[string]string{ackv1alpha1.AnnotationTeamID: "team-a"},
			cms:    map[string]map[string]string{ackrtcache.ACKRoleTeamMap: {"team-a": teamRole}},
			wantMF: []managerForCall{{"222222222222", "us-west-2", teamRole}}},
		{name: "an owner account without CARM never gets the controller's role", enable: false,
			ann:     map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:     map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}},
			wantRes: &unavail},
		{name: "service-level team role preferred", gates: []string{featuregate.TeamLevelCARM, featuregate.ServiceLevelCARM}, enable: true,
			ann:    map[string]string{ackv1alpha1.AnnotationTeamID: "team-a"},
			cms:    map[string]map[string]string{ackrtcache.ACKRoleTeamMap: {"team-a": "arn:aws:iam::999999999999:role/x", "bookstore.team-a": teamRole}},
			wantMF: []managerForCall{{"222222222222", "us-west-2", teamRole}}},
		{name: "service-level gate off ignores service key", enable: true,
			ann:     map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:     map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"bookstore.333333333333": accountRole}},
			wantRes: &unavail},
		{name: "empty role value is unavailable", enable: true,
			ann:     map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:     map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": ""}},
			wantRes: &unavail},
		{name: "no configmap is unavailable", enable: true,
			ann: map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"}, wantRes: &unavail},
		{name: "aws-cn role", enable: true,
			ann:    map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:    map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": "arn:aws-cn:iam::333333333333:role/ack"}},
			wantMF: []managerForCall{{"333333333333", "us-west-2", "arn:aws-cn:iam::333333333333:role/ack"}}},
		{name: "aws-us-gov role", enable: true,
			ann:    map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:    map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": "arn:aws-us-gov:iam::333333333333:role/ack"}},
			wantMF: []managerForCall{{"333333333333", "us-west-2", "arn:aws-us-gov:iam::333333333333:role/ack"}}},
		{name: "role ARN in other account than annotation is trusted", enable: true,
			ann:    map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:    map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": "arn:aws:iam::444444444444:role/ack"}},
			wantMF: []managerForCall{{"444444444444", "us-west-2", "arn:aws:iam::444444444444:role/ack"}}},
		{name: "status account + annotation change reports account drift", enable: true,
			ann:      map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cms:      map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}},
			cr:       newBook(managed(), withARN(bookARN), withOwnerAccount("111111111111")),
			wantErr:  "Resource already exists in account 111111111111, but the role used for reconciliation is in account 333333333333. ",
			wantCond: recoverable},
		{name: "status account foreign, no annotation, CARM lookup by status account", enable: true,
			cms:    map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}},
			cr:     newBook(managed(), withARN(bookARN), withOwnerAccount("333333333333")),
			wantMF: []managerForCall{{"333333333333", "us-west-2", accountRole}}},
		{name: "namespace default region vs status region drifts", enable: true,
			ann:      map[string]string{ackv1alpha1.AnnotationDefaultRegion: "eu-west-1"},
			cr:       newBook(managed(), withARN(bookARN), withRegion("us-west-2")),
			wantErr:  "Resource already exists in region us-west-2, but the desired state specifies region eu-west-1. ",
			wantCond: recoverable},
		{name: "resource region annotation beats namespace default", enable: true,
			ann:    map[string]string{ackv1alpha1.AnnotationDefaultRegion: "eu-west-1"},
			cr:     newBook(managed(), withARN(bookARN), withAnnotations(ackv1alpha1.AnnotationRegion, "ap-south-1")),
			wantMF: []managerForCall{{"111111111111", "ap-south-1", ""}}},
		{name: "deleting with missing role requeues and keeps finalizer", enable: true,
			ann:     map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"},
			cr:      newBook(managed(), beingDeleted(), withARN(bookARN)),
			wantRes: &unavail},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var ns *corev1.Namespace = probeNS(c.ann, nil)
			caches, _ := probeCARM(t, c.gates, ns, c.cms)
			require.Eventually(t, func() bool {
				return caches.Namespaces.GetLabels(bookNamespace) != nil || len(c.ann) == 0 || func() bool {
					_, a := caches.Namespaces.GetOwnerAccountID(bookNamespace)
					_, b := caches.Namespaces.GetTeamID(bookNamespace)
					_, d := caches.Namespaces.GetDefaultRegion(bookNamespace)
					return a || b || d
				}()
			}, 5*time.Second, 10*time.Millisecond)
			cr := c.cr
			if cr == nil {
				cr = newBook(managed(), withARN(bookARN))
			}
			env := newEnv(t, append(carmOpts(caches, c.enable, c.gates...), withCR(cr), withManager(&fakeRM{readOne: readOneReturns()}))...)
			res, err := env.reconcile(context.Background())
			if c.wantErr != "" {
				require.ErrorContains(t, err, c.wantErr)
			} else {
				require.NoError(t, err)
			}
			if c.wantRes != nil {
				assert.Equal(t, *c.wantRes, res)
				if *c.wantRes == unavail {
					assert.Empty(t, env.rmf.managerFor)
					assert.Equal(t, ackcondition.UnavailableIAMRoleMessage, *ackcondition.Synced(env.stored()).Message)
					assert.NotNil(t, env.stored())
				}
			}
			if c.wantMF != nil {
				assert.Equal(t, c.wantMF, env.rmf.managerFor)
			}
			if c.wantCond != nil {
				assert.Equal(t, c.wantCond, conditionStatuses(env.stored()))
			}
		})
	}
}

// Namespace annotation / ConfigMap edits after cache sync take effect on the next reconcile.
func TestCARM_ChangesAfterSync(t *testing.T) {
	caches, cs := probeCARM(t, nil, probeNS(nil, nil), map[string]map[string]string{ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}})
	env := newEnv(t, append(carmOpts(caches, true), withCR(newBook(managed(), withARN(bookARN))), withManager(&fakeRM{readOne: readOneReturns()}))...)
	_, err := env.reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ackv1alpha1.AWSResourceName(""), env.rmf.managerFor[0].role)

	_, err = cs.CoreV1().Namespaces().Update(context.Background(), probeNS(map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"}, nil), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, ok := caches.Namespaces.GetOwnerAccountID(bookNamespace); return ok }, 5*time.Second, 10*time.Millisecond)
	_, err = env.reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, managerForCall{"333333333333", "us-west-2", accountRole}, env.rmf.managerFor[1])

	require.NoError(t, cs.CoreV1().ConfigMaps("ack-system").Delete(context.Background(), ackrtcache.ACKRoleAccountMap, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, err := caches.Accounts.GetValue("333333333333")
		return err == ackrtcache.ErrCARMConfigMapNotFound
	}, 5*time.Second, 10*time.Millisecond)
	res, err := env.reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay}, res)
	assert.Len(t, env.rmf.managerFor, 2)

	_, err = cs.CoreV1().Namespaces().Update(context.Background(), probeNS(nil, nil), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, ok := caches.Namespaces.GetOwnerAccountID(bookNamespace); return !ok }, 5*time.Second, 10*time.Millisecond)
	_, err = env.reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ackv1alpha1.AWSResourceName(""), env.rmf.managerFor[2].role)
	assert.Equal(t, corev1.ConditionTrue, ackcondition.Synced(env.stored()).Status, "Unavailable condition is cleared once fixed")
}

// IRS: namespace-label selector, resource-label selector, label change after sync,
// selector removal clears IAMRoleSelected.
func TestCARM_IRSSelectors(t *testing.T) {
	t.Run("by namespace label, label added after sync", func(t *testing.T) {
		irs, _, nsc := probeIRS(t, probeNS(nil, nil), nsSelector("sel", selRole, nil, map[string]string{"team": "a"}, nil))
		env := newEnv(t, withCR(newBook(managed(), withARN(bookARN), withOwnerAccount("111111111111"))), withManager(&fakeRM{readOne: readOneReturns()}), withFeatureGates(featuregate.IAMRoleSelector), withIRSCache(irs))
		_, err := env.reconcile(context.Background())
		require.NoError(t, err)
		assert.Equal(t, ackv1alpha1.AWSResourceName(""), env.rmf.managerFor[0].role)
		_, err = nsc.CoreV1().Namespaces().Update(context.Background(), probeNS(nil, map[string]string{"team": "a"}), metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return irs.Namespaces.GetLabels(bookNamespace)["team"] == "a" }, 5*time.Second, 10*time.Millisecond)
		_, err = env.reconcile(context.Background())
		// Resource was created in controller account → switching role is an account drift.
		require.ErrorContains(t, err, "Resource already exists in account")
	})
	t.Run("by resource label", func(t *testing.T) {
		irs, _, _ := probeIRS(t, nil, nsSelector("sel", selRole, nil, nil, map[string]string{"app": "x"}))
		cr := newBook()
		cr.obj.SetLabels(map[string]string{"app": "x"})
		env := newEnv(t, withCR(cr), withManager(&fakeRM{readOne: readOneSequence(ackerr.NotFound)}), withFeatureGates(featuregate.IAMRoleSelector), withIRSCache(irs))
		_, err := env.reconcile(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []managerForCall{{"222222222222", "us-west-2", selRole}}, env.rmf.managerFor)
		require.NotNil(t, ackcondition.IAMRoleSelected(env.stored()))
	})
	t.Run("selector gate off ignores selectors", func(t *testing.T) {
		irs, _, _ := probeIRS(t, nil, nsSelector("sel", selRole, []string{bookNamespace}, nil, nil))
		env := newEnv(t, withCR(newBook()), withManager(&fakeRM{readOne: readOneSequence(ackerr.NotFound)}), withIRSCache(irs))
		_, err := env.reconcile(context.Background())
		require.NoError(t, err)
		assert.Equal(t, ackv1alpha1.AWSResourceName(""), env.rmf.managerFor[0].role)
	})
	t.Run("selector removed: IAMRoleSelected cleared on next sync", func(t *testing.T) {
		irs, dyn, _ := probeIRS(t, nil, nsSelector("sel", selRole, []string{bookNamespace}, nil, nil))
		env := newEnv(t, withCR(newBook(managed(), withARN(bookARN))), withManager(&fakeRM{readOne: readOneReturns()}), withFeatureGates(featuregate.IAMRoleSelector), withIRSCache(irs))
		_, err := env.reconcile(context.Background())
		require.NoError(t, err)
		require.NotNil(t, ackcondition.IAMRoleSelected(env.stored()))
		require.NoError(t, dyn.Resource(irsGVR).Delete(context.Background(), "sel", metav1.DeleteOptions{}))
		require.Eventually(t, func() bool { return len(irs.ListSelectors()) == 0 }, 5*time.Second, 10*time.Millisecond)
		_, err = env.reconcile(context.Background())
		require.NoError(t, err)
		assert.Nil(t, ackcondition.IAMRoleSelected(env.stored()))
	})
	t.Run("selector updated to invalid ARN is dropped", func(t *testing.T) {
		irs, dyn, _ := probeIRS(t, nil, nsSelector("sel", selRole, []string{bookNamespace}, nil, nil))
		bad := selectorObj(t, nsSelector("sel", "garbage", []string{bookNamespace}, nil, nil))
		_, err := dyn.Resource(irsGVR).Update(context.Background(), bad, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return len(irs.ListSelectors()) == 0 }, 5*time.Second, 10*time.Millisecond)
	})
}

// Cache churn concurrent with reconciles, for -race: namespace/configmap churn concurrent with reconciles.
func TestCARM_CacheChurn(t *testing.T) {
	ns := probeNS(map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"}, map[string]string{"team": "a"})
	caches, cs := probeCARM(t, []string{featuregate.TeamLevelCARM}, ns, map[string]map[string]string{
		ackrtcache.ACKRoleAccountMap: {"333333333333": accountRole}, ackrtcache.ACKRoleTeamMap: {"t": teamRole}})
	irs, dyn, nsc := probeIRS(t, ns, nsSelector("sel", selRole, nil, map[string]string{"team": "a"}, nil))
	env := newEnv(t, append(carmOpts(caches, true, featuregate.IAMRoleSelector, featuregate.TeamLevelCARM),
		withCR(newBook(managed(), withARN(bookARN))), withManager(&fakeRM{readOne: readOneReturns()}), withIRSCache(irs))...)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			a := map[string]string{ackv1alpha1.AnnotationOwnerAccountID: "333333333333"}
			if i%2 == 0 {
				a[ackv1alpha1.AnnotationTeamID] = "t"
			}
			n := probeNS(a, map[string]string{"team": "a"})
			_, _ = cs.CoreV1().Namespaces().Update(context.Background(), n, metav1.UpdateOptions{})
			_, _ = nsc.CoreV1().Namespaces().Update(context.Background(), n, metav1.UpdateOptions{})
			s := selectorObj(t, nsSelector("sel", selRole, nil, map[string]string{"team": "a"}, nil))
			if i%3 == 0 {
				_ = dyn.Resource(irsGVR).Delete(context.Background(), "sel", metav1.DeleteOptions{})
			} else {
				_, _ = dyn.Resource(irsGVR).Create(context.Background(), s, metav1.CreateOptions{})
			}
		}
	}()
	for i := 0; i < 50; i++ {
		_, _ = env.reconcile(context.Background())
	}
	<-done
}
