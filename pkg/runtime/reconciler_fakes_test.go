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
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8srt "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlrtzap "sigs.k8s.io/controller-runtime/pkg/log/zap"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	"github.com/aws-controllers-k8s/runtime/pkg/runtime/iamroleselector"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

const (
	bookNamespace = "default"
	bookName      = "mybook"
	bookFinalizer = "finalizers.bookstore.services.k8s.aws/Book"
)

var (
	bookGVK     = schema.GroupVersionKind{Group: "bookstore.services.k8s.aws", Version: "v1alpha1", Kind: "Book"}
	bookRequest = ctrlrt.Request{NamespacedName: types.NamespacedName{Namespace: bookNamespace, Name: bookName}}
)

// fakeResource is an AWSResource backed by an unstructured Book. Its
// conditions are kept as typed values and written to status.conditions
// whenever the object is handed to the Kubernetes client.
type fakeResource struct {
	obj        *unstructured.Unstructured
	conditions []*ackv1alpha1.Condition
}

type bookOption func(*fakeResource)

func newBook(opts ...bookOption) *fakeResource {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	u.SetGroupVersionKind(bookGVK)
	u.SetNamespace(bookNamespace)
	u.SetName(bookName)
	u.SetGeneration(1)
	r := &fakeResource{obj: u}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func withAnnotations(kv ...string) bookOption {
	return func(r *fakeResource) {
		a := r.obj.GetAnnotations()
		if a == nil {
			a = map[string]string{}
		}
		for i := 0; i+1 < len(kv); i += 2 {
			a[kv[i]] = kv[i+1]
		}
		r.obj.SetAnnotations(a)
	}
}

func withSpec(field string, value interface{}) bookOption {
	return func(r *fakeResource) { r.setSpec(field, value) }
}

func withStatus(field string, value interface{}) bookOption {
	return func(r *fakeResource) {
		_ = unstructured.SetNestedField(r.obj.Object, value, "status", field)
	}
}

func withARN(arn string) bookOption {
	return func(r *fakeResource) { r.setMetadata("arn", arn) }
}

func withRegion(region string) bookOption {
	return func(r *fakeResource) { r.setMetadata("region", region) }
}

func withOwnerAccount(account string) bookOption {
	return func(r *fakeResource) { r.setMetadata("ownerAccountID", account) }
}

func managed() bookOption {
	return func(r *fakeResource) { r.obj.SetFinalizers([]string{bookFinalizer}) }
}

func beingDeleted() bookOption {
	return func(r *fakeResource) {
		now := metav1.Now()
		r.obj.SetDeletionTimestamp(&now)
	}
}

func withConditions(conditions ...*ackv1alpha1.Condition) bookOption {
	return func(r *fakeResource) { r.conditions = conditions }
}

// wasSynced gives the CR the conditions a successful reconcile leaves.
func wasSynced() bookOption {
	return withConditions(
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionTrue},
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue},
	)
}

func (r *fakeResource) setSpec(field string, value interface{}) {
	_ = unstructured.SetNestedField(r.obj.Object, value, "spec", field)
}

func (r *fakeResource) spec(field string) interface{} {
	v, _, _ := unstructured.NestedFieldNoCopy(r.obj.Object, "spec", field)
	return v
}

func (r *fakeResource) status(field string) interface{} {
	v, _, _ := unstructured.NestedFieldNoCopy(r.obj.Object, "status", field)
	return v
}

func (r *fakeResource) setMetadata(field, value string) {
	_ = unstructured.SetNestedField(r.obj.Object, value, "status", "ackResourceMetadata", field)
}

func (r *fakeResource) metadata(field string) *string {
	v, ok, _ := unstructured.NestedString(r.obj.Object, "status", "ackResourceMetadata", field)
	if !ok {
		return nil
	}
	return &v
}

func (r *fakeResource) Conditions() []*ackv1alpha1.Condition         { return r.conditions }
func (r *fakeResource) ReplaceConditions(c []*ackv1alpha1.Condition) { r.conditions = c }
func (r *fakeResource) IsBeingDeleted() bool                         { return r.obj.GetDeletionTimestamp() != nil }

func (r *fakeResource) Identifiers() acktypes.AWSResourceIdentifiers {
	ids := fakeIdentifiers{}
	if v := r.metadata("arn"); v != nil {
		arn := ackv1alpha1.AWSResourceName(*v)
		ids.arn = &arn
	}
	if v := r.metadata("ownerAccountID"); v != nil {
		account := ackv1alpha1.AWSAccountID(*v)
		ids.account = &account
	}
	if v := r.metadata("region"); v != nil {
		region := ackv1alpha1.AWSRegion(*v)
		ids.region = &region
	}
	return ids
}

// RuntimeObject writes the conditions to the object's status, as a generated
// resource holds them there.
func (r *fakeResource) RuntimeObject() client.Object {
	if len(r.conditions) == 0 {
		unstructured.RemoveNestedField(r.obj.Object, "status", "conditions")
		return r.obj
	}
	_ = unstructured.SetNestedSlice(r.obj.Object, conditionsToJSON(r.conditions), "status", "conditions")
	return r.obj
}

// MetaObject returns a view of the metadata only, as the ObjectMeta of a
// generated resource, so metadata comparisons ignore the spec.
func (r *fakeResource) MetaObject() metav1.Object {
	if _, ok := r.obj.Object["metadata"].(map[string]interface{}); !ok {
		r.obj.Object["metadata"] = map[string]interface{}{}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": r.obj.Object["metadata"]}}
}

func (r *fakeResource) SetObjectMeta(meta metav1.ObjectMeta) {
	m, _ := k8srt.DefaultUnstructuredConverter.ToUnstructured(&meta)
	r.obj.Object["metadata"] = m
}

func (r *fakeResource) SetIdentifiers(ids *ackv1alpha1.AWSIdentifiers) error {
	if ids.ARN != nil {
		r.setMetadata("arn", string(*ids.ARN))
	}
	if ids.NameOrID != "" {
		r.setSpec("name", ids.NameOrID)
	}
	return nil
}

// SetStatus copies src's status, conditions included, as a generated
// resource's SetStatus does.
func (r *fakeResource) SetStatus(src acktypes.AWSResource) {
	s := src.(*fakeResource)
	if status, ok := s.obj.Object["status"].(map[string]interface{}); ok {
		r.obj.Object["status"] = k8srt.DeepCopyJSONValue(status)
	} else {
		delete(r.obj.Object, "status")
	}
	r.conditions = copyConditions(s.conditions)
}

func (r *fakeResource) DeepCopy() acktypes.AWSResource {
	return &fakeResource{obj: r.obj.DeepCopy(), conditions: copyConditions(r.conditions)}
}

// PopulateResourceFromAnnotation sets the arn field as the ARN and any other
// field in the spec. A fail field fails it with its value.
func (r *fakeResource) PopulateResourceFromAnnotation(fields map[string]string) error {
	if msg, ok := fields["fail"]; ok {
		return errors.New(msg)
	}
	for k, v := range fields {
		if k == "arn" {
			r.setMetadata("arn", v)
			continue
		}
		r.setSpec(k, v)
	}
	return nil
}

type fakeIdentifiers struct {
	arn     *ackv1alpha1.AWSResourceName
	account *ackv1alpha1.AWSAccountID
	region  *ackv1alpha1.AWSRegion
}

func (i fakeIdentifiers) ARN() *ackv1alpha1.AWSResourceName         { return i.arn }
func (i fakeIdentifiers) OwnerAccountID() *ackv1alpha1.AWSAccountID { return i.account }
func (i fakeIdentifiers) Region() *ackv1alpha1.AWSRegion            { return i.region }
func (i fakeIdentifiers) Partition() *ackv1alpha1.AWSPartition      { return nil }

func copyConditions(in []*ackv1alpha1.Condition) []*ackv1alpha1.Condition {
	if in == nil {
		return nil
	}
	out := make([]*ackv1alpha1.Condition, len(in))
	for i, c := range in {
		out[i] = c.DeepCopy()
	}
	return out
}

func conditionsToJSON(conditions []*ackv1alpha1.Condition) []interface{} {
	b, _ := json.Marshal(conditions)
	var raw []interface{}
	_ = json.Unmarshal(b, &raw)
	return raw
}

func conditionsFromJSON(obj *unstructured.Unstructured) []*ackv1alpha1.Condition {
	raw, ok, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !ok {
		return nil
	}
	b, _ := json.Marshal(raw)
	var conditions []*ackv1alpha1.Condition
	_ = json.Unmarshal(b, &conditions)
	return conditions
}

// fakeDescriptor describes Books. A resource is managed when it holds the
// Book finalizer, and Delta compares the spec field by field unless delta is
// set.
type fakeDescriptor struct {
	delta func(a, b acktypes.AWSResource) *ackcompare.Delta
}

func (d *fakeDescriptor) GroupVersionKind() schema.GroupVersionKind { return bookGVK }

func (d *fakeDescriptor) EmptyRuntimeObject() client.Object {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(bookGVK)
	return u
}

func (d *fakeDescriptor) ResourceFromRuntimeObject(obj client.Object) acktypes.AWSResource {
	u := obj.(*unstructured.Unstructured)
	return &fakeResource{obj: u, conditions: conditionsFromJSON(u)}
}

func (d *fakeDescriptor) Delta(a, b acktypes.AWSResource) *ackcompare.Delta {
	if d.delta != nil {
		return d.delta(a, b)
	}
	return bookSpecDelta(a, b)
}

func (d *fakeDescriptor) IsManaged(res acktypes.AWSResource) bool {
	return slices.Contains(res.MetaObject().GetFinalizers(), bookFinalizer)
}

func (d *fakeDescriptor) MarkManaged(res acktypes.AWSResource) {
	if !d.IsManaged(res) {
		res.MetaObject().SetFinalizers(append(res.MetaObject().GetFinalizers(), bookFinalizer))
	}
}

func (d *fakeDescriptor) MarkUnmanaged(res acktypes.AWSResource) {
	res.MetaObject().SetFinalizers(slices.DeleteFunc(res.MetaObject().GetFinalizers(), func(f string) bool {
		return f == bookFinalizer
	}))
}

func (d *fakeDescriptor) MarkAdopted(res acktypes.AWSResource) {
	a := res.MetaObject().GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	a[ackv1alpha1.AnnotationAdopted] = "true"
	res.MetaObject().SetAnnotations(a)
}

// bookSpecDelta reports each top-level spec field that differs between a and b.
func bookSpecDelta(a, b acktypes.AWSResource) *ackcompare.Delta {
	delta := ackcompare.NewDelta()
	as, _, _ := unstructured.NestedMap(a.(*fakeResource).obj.Object, "spec")
	bs, _, _ := unstructured.NestedMap(b.(*fakeResource).obj.Object, "spec")
	keys := map[string]struct{}{}
	for k := range as {
		keys[k] = struct{}{}
	}
	for k := range bs {
		keys[k] = struct{}{}
	}
	for k := range keys {
		if !reflect.DeepEqual(as[k], bs[k]) {
			delta.Add("Spec."+k, as[k], bs[k])
		}
	}
	return delta
}

// fakePreDeleteDescriptor also computes a pre-delete delta.
type fakePreDeleteDescriptor struct {
	fakeDescriptor
	deltaForPreDelete func(a, b acktypes.AWSResource) (*ackcompare.Delta, acktypes.AWSResource)
}

func (d *fakePreDeleteDescriptor) DeltaForPreDelete(a, b acktypes.AWSResource) (*ackcompare.Delta, acktypes.AWSResource) {
	return d.deltaForPreDelete(a, b)
}

// fakeRM is an AWSResourceManager whose methods run the matching func
// field, or a default when it is nil. It records the name of every call.
type fakeRM struct {
	readOne     func(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error)
	create      func(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error)
	update      func(ctx context.Context, desired, latest acktypes.AWSResource, delta *ackcompare.Delta) (acktypes.AWSResource, error)
	delete      func(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error)
	lateInit    func(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error)
	isSynced    func(ctx context.Context, res acktypes.AWSResource) (bool, error)
	resolveRefs func(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, bool, error)
	ensureTags  func(res acktypes.AWSResource) error

	mu    sync.Mutex
	calls []string
}

func (m *fakeRM) record(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call)
}

// count returns how many times call was made.
func (m *fakeRM) count(call string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c == call {
			n++
		}
	}
	return n
}

// awsCalls returns the calls that reach AWS, in order.
func (m *fakeRM) awsCalls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []string{}
	for _, c := range m.calls {
		switch c {
		case "ReadOne", "Create", "Update", "Delete":
			out = append(out, c)
		}
	}
	return out
}

func (m *fakeRM) ReadOne(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
	m.record("ReadOne")
	if m.readOne == nil {
		return nil, ackerr.NotFound
	}
	return m.readOne(ctx, res)
}

// Create returns createdBook(res) unless create is set.
func (m *fakeRM) Create(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
	m.record("Create")
	if m.create != nil {
		return m.create(ctx, res)
	}
	return createdBook(res), nil
}

// createdBook returns a copy of res with the ARN AWS gives it.
func createdBook(res acktypes.AWSResource) acktypes.AWSResource {
	created := res.DeepCopy().(*fakeResource)
	created.setMetadata("arn", "arn:aws:bookstore:us-west-2:111111111111:book/"+bookName)
	return created
}

func (m *fakeRM) Update(ctx context.Context, desired, latest acktypes.AWSResource, delta *ackcompare.Delta) (acktypes.AWSResource, error) {
	m.record("Update")
	if m.update != nil {
		return m.update(ctx, desired, latest, delta)
	}
	return desired.DeepCopy(), nil
}

func (m *fakeRM) Delete(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
	m.record("Delete")
	if m.delete != nil {
		return m.delete(ctx, res)
	}
	return nil, nil
}

func (m *fakeRM) ARNFromName(name string) string { return "arn:aws:bookstore:::" + name }

func (m *fakeRM) LateInitialize(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
	m.record("LateInitialize")
	if m.lateInit != nil {
		return m.lateInit(ctx, res)
	}
	return res, nil
}

func (m *fakeRM) IsSynced(ctx context.Context, res acktypes.AWSResource) (bool, error) {
	m.record("IsSynced")
	if m.isSynced != nil {
		return m.isSynced(ctx, res)
	}
	return true, nil
}

func (m *fakeRM) EnsureTags(_ context.Context, res acktypes.AWSResource, _ acktypes.ServiceControllerMetadata) error {
	m.record("EnsureTags")
	if m.ensureTags != nil {
		return m.ensureTags(res)
	}
	return nil
}

func (m *fakeRM) FilterSystemTags(acktypes.AWSResource, []string) {}

func (m *fakeRM) ResolveReferences(ctx context.Context, _ client.Reader, res acktypes.AWSResource) (acktypes.AWSResource, bool, error) {
	m.record("ResolveReferences")
	if m.resolveRefs != nil {
		return m.resolveRefs(ctx, res)
	}
	return res, false, nil
}

func (m *fakeRM) ClearResolvedReferences(res acktypes.AWSResource) acktypes.AWSResource {
	return res.DeepCopy()
}

// ensuringManager is a fakeRM that also restores references.
type ensuringManager struct {
	*fakeRM
	ensure func(desired, latest acktypes.AWSResource) acktypes.AWSResource
}

func (m *ensuringManager) EnsureReferences(desired, latest acktypes.AWSResource) acktypes.AWSResource {
	m.record("EnsureReferences")
	return m.ensure(desired, latest)
}

// readOneReturns makes ReadOne return a copy of res with the given changes.
func readOneReturns(change ...bookOption) func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
	return func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
		observed := res.DeepCopy().(*fakeResource)
		for _, c := range change {
			c(observed)
		}
		return observed, nil
	}
}

// readOneSequence makes ReadOne return the errors in turn, then the resource
// it is given.
func readOneSequence(errs ...error) func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
	var mu sync.Mutex
	n := 0
	return func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n <= len(errs) && errs[n-1] != nil {
			return nil, errs[n-1]
		}
		return res.DeepCopy(), nil
	}
}

type fakeFactory struct {
	rd             acktypes.AWSResourceDescriptor
	rm             acktypes.AWSResourceManager
	managerForErr  error
	requeueSeconds int

	managerFor []managerForCall
}

func (f *fakeFactory) ResourceDescriptor() acktypes.AWSResourceDescriptor { return f.rd }

func (f *fakeFactory) ManagerFor(
	_ ackcfg.Config, _ aws.Config, _ logr.Logger, _ *ackmetrics.Metrics, _ acktypes.Reconciler,
	account ackv1alpha1.AWSAccountID, region ackv1alpha1.AWSRegion, role ackv1alpha1.AWSResourceName,
) (acktypes.AWSResourceManager, error) {
	f.managerFor = append(f.managerFor, managerForCall{account: account, region: region, role: role})
	return f.rm, f.managerForErr
}

func (f *fakeFactory) IsAdoptable() bool            { return true }
func (f *fakeFactory) RequeueOnSuccessSeconds() int { return f.requeueSeconds }

// fakeServiceController returns the bookstore metadata and an AWS config, and
// records the endpoint each config was made for. Its other methods are not
// used by the reconciler.
type fakeServiceController struct {
	acktypes.ServiceController
	configErr error
	endpoints []string
	rmfs      map[string]acktypes.AWSResourceManagerFactory
}

func (s *fakeServiceController) GetResourceManagerFactories() map[string]acktypes.AWSResourceManagerFactory {
	return s.rmfs
}

func (s *fakeServiceController) GetMetadata() acktypes.ServiceControllerMetadata {
	return acktypes.ServiceControllerMetadata{ServiceAlias: "bookstore"}
}

func (s *fakeServiceController) NewAWSConfig(
	_ context.Context, _ ackv1alpha1.AWSRegion, endpoint *string, _ ackv1alpha1.AWSResourceName,
	_ schema.GroupVersionKind, _ map[string]string,
) (aws.Config, error) {
	s.endpoints = append(s.endpoints, *endpoint)
	return aws.Config{}, s.configErr
}

// testEnv is a reconciler for Books on a fake Kubernetes client, with a fake
// resource manager.
type testEnv struct {
	t  *testing.T
	r  *resourceReconciler
	kc client.WithWatch
	// server is the API server, without the interceptors of kc.
	server client.WithWatch
	rm     *fakeRM
	// mgr is the manager the reconciler uses: rm, or a wrapper of it.
	mgr acktypes.AWSResourceManager
	rmf *fakeFactory
	sc  *fakeServiceController

	mu sync.Mutex
	// writes records each write to the API server: "spec" or "status".
	writes []string
	// statusPatches holds the status of each status patch sent.
	statusPatches []map[string]interface{}
}

type envConfig struct {
	cfg     ackcfg.Config
	objects []client.Object
	rd      acktypes.AWSResourceDescriptor
	rm      acktypes.AWSResourceManager
	carm    ackrtcache.Caches
	irs     *iamroleselector.Cache
	debug   bool

	patch       func(apply func() error) error
	statusPatch func(ctx context.Context, n int, apply func() error) error
	get         func(ctx context.Context, n int) error
}

type envOption func(*envConfig)

// withCR stores res on the API server.
func withCR(res *fakeResource) envOption {
	return func(c *envConfig) { c.objects = append(c.objects, res.DeepCopy().RuntimeObject()) }
}

func withConfig(f func(*ackcfg.Config)) envOption {
	return func(c *envConfig) { f(&c.cfg) }
}

func withFeatureGates(gates ...string) envOption {
	return func(c *envConfig) {
		for _, g := range gates {
			c.cfg.FeatureGates[g] = featuregate.Feature{Enabled: true}
		}
	}
}

func withoutFeatureGates(gates ...string) envOption {
	return func(c *envConfig) {
		for _, g := range gates {
			delete(c.cfg.FeatureGates, g)
		}
	}
}

func withDescriptor(rd acktypes.AWSResourceDescriptor) envOption {
	return func(c *envConfig) { c.rd = rd }
}

func withManager(rm acktypes.AWSResourceManager) envOption {
	return func(c *envConfig) { c.rm = rm }
}

func withCaches(carm ackrtcache.Caches) envOption {
	return func(c *envConfig) { c.carm = carm }
}

func withIRSCache(irs *iamroleselector.Cache) envOption {
	return func(c *envConfig) { c.irs = irs }
}

func withDebugLogs() envOption {
	return func(c *envConfig) { c.debug = true }
}

// onSpecPatch runs f in place of each metadata and spec patch; apply sends it.
func onSpecPatch(f func(apply func() error) error) envOption {
	return func(c *envConfig) { c.patch = f }
}

// onStatusPatch runs f in place of the status patch with index n.
func onStatusPatch(f func(ctx context.Context, n int, apply func() error) error) envOption {
	return func(c *envConfig) { c.statusPatch = f }
}

// onGet runs f before the read of the CR with index n, and fails the read
// with its error.
func onGet(f func(ctx context.Context, n int) error) envOption {
	return func(c *envConfig) { c.get = f }
}

func newEnv(t *testing.T, opts ...envOption) *testEnv {
	t.Helper()
	c := &envConfig{
		cfg: ackcfg.Config{
			FeatureGates: featuregate.FeatureGates{
				featuregate.ReadOnlyResources: {Enabled: true},
				featuregate.ResourceAdoption:  {Enabled: true},
			},
			ResourceTagKeys: []string{},
			Region:          "us-west-2",
			AccountID:       "111111111111",
		},
		rd: &fakeDescriptor{},
	}
	for _, opt := range opts {
		opt(c)
	}
	level := zapcore.InfoLevel
	if c.debug {
		level = zapcore.DebugLevel
	}
	log := ctrlrtzap.New(ctrlrtzap.UseFlagOptions(&ctrlrtzap.Options{Development: true, Level: level}))
	if c.carm.Namespaces == nil {
		c.carm = ackrtcache.New(log, ackrtcache.Config{}, c.cfg.FeatureGates)
	}
	if c.irs == nil {
		c.irs = iamroleselector.NewCache(log)
	}

	env := &testEnv{t: t, sc: &fakeServiceController{}}
	fm, _ := c.rm.(*fakeRM)
	if c.rm == nil {
		fm = &fakeRM{}
		c.rm = fm
	}
	env.rm = fm
	env.mgr = c.rm
	if em, ok := c.rm.(*ensuringManager); ok {
		env.rm = em.fakeRM
	}
	env.rmf = &fakeFactory{rd: c.rd, rm: c.rm}

	var gets, statusPatches int
	status := &unstructured.Unstructured{}
	status.SetGroupVersionKind(bookGVK)
	env.server = fake.NewClientBuilder().
		WithObjects(c.objects...).
		WithStatusSubresource(status).
		Build()
	env.kc = interceptor.NewClient(env.server, interceptor.Funcs{
		Get: func(ctx context.Context, kc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			env.mu.Lock()
			n := gets
			gets++
			env.mu.Unlock()
			if c.get != nil {
				if err := c.get(ctx, n); err != nil {
					return err
				}
			}
			return kc.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, kc client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			env.record("spec", nil)
			apply := func() error { return kc.Patch(ctx, obj, patch, opts...) }
			if c.patch != nil {
				return c.patch(apply)
			}
			return apply()
		},
		SubResourcePatch: func(ctx context.Context, kc client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			data, err := patch.Data(obj)
			require.NoError(t, err)
			var sent map[string]interface{}
			require.NoError(t, json.Unmarshal(data, &sent))
			s, _ := sent["status"].(map[string]interface{})
			env.mu.Lock()
			n := statusPatches
			statusPatches++
			env.mu.Unlock()
			env.record("status", s)
			apply := func() error { return kc.SubResource(sub).Patch(ctx, obj, patch, opts...) }
			if c.statusPatch != nil {
				return c.statusPatch(ctx, n, apply)
			}
			return apply()
		},
	})

	env.r = NewReconcilerWithClient(
		env.sc, env.kc, env.rmf, log, c.cfg, ackmetrics.NewMetrics("bookstore"), c.carm, c.irs,
	).(*resourceReconciler)
	env.r.apiReader = env.kc
	return env
}

func (e *testEnv) record(write string, status map[string]interface{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.writes = append(e.writes, write)
	if write == "status" {
		e.statusPatches = append(e.statusPatches, status)
	}
}

func (e *testEnv) countWrites(write string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, w := range e.writes {
		if w == write {
			n++
		}
	}
	return n
}

// stored returns the CR as the API server stores it, or nil once it is gone.
func (e *testEnv) stored() *fakeResource {
	e.t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(bookGVK)
	if err := e.server.Get(context.Background(), bookRequest.NamespacedName, u); err != nil {
		require.True(e.t, strings.Contains(err.Error(), "not found"), "reading the CR: %v", err)
		return nil
	}
	return &fakeResource{obj: u, conditions: conditionsFromJSON(u)}
}

// sync runs Sync on desired as the API server stores it.
func (e *testEnv) sync(desired *fakeResource) (*fakeResource, error) {
	e.t.Helper()
	latest, err := e.r.Sync(context.Background(), e.mgr, desired)
	if ackcompare.IsNil(latest) {
		return nil, err
	}
	return latest.(*fakeResource), err
}

func (e *testEnv) reconcile(ctx context.Context) (ctrlrt.Result, error) {
	return e.r.Reconcile(ctx, bookRequest)
}

// irsServer is the API server an IAMRoleSelector cache lists from.
type irsServer struct {
	ns        *corev1.Namespace
	selectors []*ackv1alpha1.IAMRoleSelector
	// noCRD makes the API server answer 404 to IAMRoleSelectors.
	noCRD bool
	// release, when set, holds every LIST until it is closed.
	release chan struct{}
}

// start runs a cache on the server without waiting for it to sync.
func (s irsServer) start(t *testing.T) *iamroleselector.Cache {
	t.Helper()
	gvr := schema.GroupVersionResource{Group: "services.k8s.aws", Version: "v1alpha1", Resource: "iamroleselectors"}
	var objs []k8srt.Object
	for _, sel := range s.selectors {
		obj, err := k8srt.DefaultUnstructuredConverter.ToUnstructured(sel)
		require.NoError(t, err)
		u := &unstructured.Unstructured{Object: obj}
		u.SetAPIVersion("services.k8s.aws/v1alpha1")
		u.SetKind("IAMRoleSelector")
		objs = append(objs, u)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		k8srt.NewScheme(), map[schema.GroupVersionResource]string{gvr: "IAMRoleSelectorList"}, objs...,
	)
	ns := s.ns
	if ns == nil {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bookNamespace}}
	}
	nsClient := k8sfake.NewSimpleClientset(ns)
	if s.noCRD {
		notFound := apierrors.NewNotFound(gvr.GroupResource(), "")
		dyn.PrependReactor("list", "iamroleselectors", func(k8stesting.Action) (bool, k8srt.Object, error) {
			return true, nil, notFound
		})
		dyn.PrependWatchReactor("iamroleselectors", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, nil, notFound
		})
	} else {
		nsClient.Resources = []*metav1.APIResourceList{{
			GroupVersion: gvr.GroupVersion().String(),
			APIResources: []metav1.APIResource{{Name: gvr.Resource, Kind: "IAMRoleSelector"}},
		}}
	}
	if s.release != nil {
		wait := func(k8stesting.Action) (bool, k8srt.Object, error) {
			<-s.release
			return false, nil, nil
		}
		dyn.PrependReactor("list", "iamroleselectors", wait)
		nsClient.PrependReactor("list", "namespaces", wait)
	}
	cache := iamroleselector.NewCache(ctrlrtzap.New(ctrlrtzap.UseDevMode(true)))
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	cache.Run(dyn, nsClient, stop)
	return cache
}

// waitForIRSCache waits for cache to sync and hold want selectors.
func waitForIRSCache(t *testing.T, cache *iamroleselector.Cache, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.True(t, cache.WaitForCacheSync(ctx))
	require.Eventually(t, func() bool { return len(cache.ListSelectors()) == want }, 10*time.Second, 10*time.Millisecond)
}

// runIRSCache runs a synced cache holding selectors.
func runIRSCache(t *testing.T, selectors ...*ackv1alpha1.IAMRoleSelector) *iamroleselector.Cache {
	t.Helper()
	return runIRSCacheWithNamespace(t, nil, selectors...)
}

// runIRSCacheWithNamespace is runIRSCache with the Book's namespace.
func runIRSCacheWithNamespace(t *testing.T, ns *corev1.Namespace, selectors ...*ackv1alpha1.IAMRoleSelector) *iamroleselector.Cache {
	t.Helper()
	cache := irsServer{ns: ns, selectors: selectors}.start(t)
	waitForIRSCache(t, cache, len(selectors))
	return cache
}

// managerForCall records the account, region and role a resource manager was
// requested for.
type managerForCall struct {
	account ackv1alpha1.AWSAccountID
	region  ackv1alpha1.AWSRegion
	role    ackv1alpha1.AWSResourceName
}

const bookARN = "arn:aws:bookstore:us-west-2:111111111111:book/mybook"

var (
	// apiErr is an error returned by an AWS API.
	apiErr = &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "denied"}

	resynced       = ctrlrt.Result{RequeueAfter: defaultResyncPeriod}
	requeuedNotYet = ctrlrt.Result{RequeueAfter: requeue.DefaultRequeueAfterDuration}

	syncedTrue = map[string]string{
		string(ackv1alpha1.ConditionTypeResourceSynced): "True",
		string(ackv1alpha1.ConditionTypeReady):          "True",
	}
	syncedFalse = map[string]string{
		string(ackv1alpha1.ConditionTypeResourceSynced): "False",
		string(ackv1alpha1.ConditionTypeReady):          "False",
	}
	syncedUnknown = map[string]string{
		string(ackv1alpha1.ConditionTypeResourceSynced): "Unknown",
		string(ackv1alpha1.ConditionTypeReady):          "Unknown",
	}
	recoverable = map[string]string{
		string(ackv1alpha1.ConditionTypeRecoverable):    "True",
		string(ackv1alpha1.ConditionTypeResourceSynced): "Unknown",
		string(ackv1alpha1.ConditionTypeReady):          "False",
	}
)

// reconcileCase reconciles cr, stored on the API server, once.
type reconcileCase struct {
	name string
	cr   *fakeResource
	rm   *fakeRM
	opts []envOption
	// bubble runs the case in a synctest bubble, for backoffs.
	bubble bool

	wantResult ctrlrt.Result
	wantErr    string
	// wantAWS is the sequence of AWS calls, when not nil.
	wantAWS []string
	// wantConditions is the status of each condition on the stored CR, when not nil.
	wantConditions map[string]string
	check          func(t *testing.T, env *testEnv)
}

func runReconcileCases(t *testing.T, cases []reconcileCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := func(t *testing.T) {
				rm := tc.rm
				if rm == nil {
					rm = &fakeRM{}
				}
				opts := []envOption{withManager(rm)}
				if tc.cr != nil {
					opts = append(opts, withCR(tc.cr))
				}
				env := newEnv(t, append(opts, tc.opts...)...)

				result, err := env.reconcile(context.Background())

				if tc.wantErr == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantErr)
				}
				assert.Equal(t, tc.wantResult, result)
				if tc.wantAWS != nil {
					assert.Equal(t, tc.wantAWS, env.rm.awsCalls())
				}
				if tc.wantConditions != nil {
					stored := env.stored()
					require.NotNil(t, stored, "the CR is gone")
					assert.Equal(t, tc.wantConditions, conditionStatuses(stored))
				}
				if tc.check != nil {
					tc.check(t, env)
				}
			}
			if tc.bubble {
				synctest.Test(t, run)
				return
			}
			run(t)
		})
	}
}

func conditionStatuses(res acktypes.ConditionManager) map[string]string {
	out := map[string]string{}
	for _, c := range res.Conditions() {
		out[string(c.Type)] = string(c.Status)
	}
	return out
}

func merged(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}
