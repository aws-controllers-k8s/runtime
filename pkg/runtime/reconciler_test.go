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
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

func TestReconcile_Request(t *testing.T) {
	runReconcileCases(t, []reconcileCase{
		{
			name:       "a CR that is gone is ignored",
			wantResult: ctrlrt.Result{},
			check: func(t *testing.T, env *testEnv) {
				assert.Empty(t, env.rmf.managerFor)
			},
		},
		{
			name: "a failed read of the CR is retried",
			cr:   newBook(),
			opts: []envOption{onGet(func(context.Context, int) error {
				return apierrors.NewServiceUnavailable("etcdserver: leader changed")
			})},
			wantErr: "leader changed",
		},
		{
			name:       "the resource manager is made for the controller's account and region",
			cr:         newBook(managed(), withARN(bookARN)),
			rm:         &fakeRM{readOne: readOneReturns()},
			wantResult: resynced,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, []managerForCall{{account: "111111111111", region: "us-west-2"}}, env.rmf.managerFor)
				assert.Equal(t, []string{""}, env.sc.endpoints)
			},
		},
		{
			name:       "a region annotation selects the region of a new resource",
			cr:         newBook(withAnnotations(ackv1alpha1.AnnotationRegion, "eu-central-1")),
			rm:         &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			wantResult: resynced,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, ackv1alpha1.AWSRegion("eu-central-1"), env.rmf.managerFor[0].region)
			},
		},
		{
			name:           "a resource whose region annotation changed reports the drift",
			cr:             newBook(managed(), withRegion("us-west-2"), withAnnotations(ackv1alpha1.AnnotationRegion, "eu-central-1")),
			wantErr:        "Resource already exists in region us-west-2, but the desired state specifies region eu-central-1. ",
			wantAWS:        []string{},
			wantConditions: recoverable,
		},
		{
			name:           "a resource in another region than the controller's reports the drift",
			cr:             newBook(managed(), withRegion("us-west-2")),
			opts:           []envOption{withConfig(func(c *ackcfg.Config) { c.Region = "eu-west-1" })},
			wantErr:        "Resource already exists in region us-west-2, but the desired state specifies region eu-west-1. ",
			wantAWS:        []string{},
			wantConditions: recoverable,
		},
		{
			name:       "a resource in its region is reconciled",
			cr:         newBook(managed(), withRegion("eu-west-1")),
			rm:         &fakeRM{readOne: readOneReturns()},
			opts:       []envOption{withConfig(func(c *ackcfg.Config) { c.Region = "eu-west-1" })},
			wantResult: resynced,
		},
		{
			name:       "the IAMRoleSelector cache must sync first",
			cr:         newBook(managed()),
			opts:       []envOption{withFeatureGates(featuregate.IAMRoleSelector)},
			wantResult: ctrlrt.Result{RequeueAfter: roleARNNotAvailableRequeueDelay},
			wantAWS:    []string{},
			check: func(t *testing.T, env *testEnv) {
				assert.Empty(t, env.writes, "nothing was observed, so the conditions stay")
			},
		},
	})
}

func TestReconcile_ManagerErrors(t *testing.T) {
	t.Run("an AWS config that cannot be made is retried", func(t *testing.T) {
		env := newEnv(t, withCR(newBook()))
		env.sc.configErr = errors.New("no credentials")
		_, err := env.reconcile(context.Background())
		require.EqualError(t, err, "no credentials")
		assert.Empty(t, env.rmf.managerFor)
	})
	t.Run("a resource manager that cannot be made is retried", func(t *testing.T) {
		env := newEnv(t, withCR(newBook()))
		env.rmf.managerForErr = errors.New("no manager")
		_, err := env.reconcile(context.Background())
		require.EqualError(t, err, "no manager")
		assert.Empty(t, env.rm.calls)
	})
}

func unstructuredRemoveSpec(r *fakeResource, field string) {
	spec, _ := r.obj.Object["spec"].(map[string]interface{})
	delete(spec, field)
}

// The controller starts shutting down while a reconcile is in flight. The
// reconcile keeps its context for shutdownGracePeriod, so it finishes with
// the right conditions instead of failing with "context canceled".
func TestReconcile_Shutdown(t *testing.T) {
	t.Run("a reconcile in flight finishes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			rm := &fakeRM{readOne: func(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				shutdown()
				time.Sleep(time.Second)
				assert.NoError(t, ctx.Err())
				return res.DeepCopy(), nil
			}}
			env := newEnv(t, withCR(newBook(managed(), withARN(bookARN))), withManager(rm))

			_, err := env.reconcile(parent)

			require.NoError(t, err)
			assert.Equal(t, syncedTrue, conditionStatuses(env.stored()))
		})
	})
	t.Run("a call in flight once the grace period has passed is canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			rm := &fakeRM{readOne: func(ctx context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				shutdown()
				start := time.Now()
				<-ctx.Done()
				assert.Equal(t, shutdownGracePeriod, time.Since(start))
				err := &smithy.OperationError{ServiceID: "Bookstore", OperationName: "DescribeBook", Err: &aws.RequestCanceledError{Err: ctx.Err()}}
				// Like a generated manager, ReadOne returns the resource with
				// a recoverable condition that carries the error.
				latest := res.DeepCopy()
				message := err.Error()
				ackcondition.SetRecoverable(latest, corev1.ConditionTrue, &message, nil)
				return latest, err
			}}
			env := newEnv(t, withCR(newBook(managed(), withARN(bookARN))), withManager(rm))

			_, err := env.reconcile(parent)

			require.ErrorIs(t, err, context.Canceled)
			stored := env.stored()
			assert.Equal(t, recoverable, conditionStatuses(stored))
			assert.Contains(t, *ackcondition.Recoverable(stored).Message, "context canceled")
		})
	})
	t.Run("a Create in flight finishes and is recorded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			rm := &fakeRM{readOne: readOneSequence(ackerr.NotFound), create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				shutdown()
				time.Sleep(time.Second)
				return createdBook(res), nil
			}}
			env := newEnv(t, withCR(newBook(managed())), withManager(rm))

			_, err := env.reconcile(parent)

			require.NoError(t, err)
			stored := env.stored()
			assert.Equal(t, syncedTrue, conditionStatuses(stored))
			assert.Equal(t, bookARN, *stored.metadata("arn"))
		})
	})
	t.Run("retries of ReadOne after Create stop once the grace period has passed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			var shutdownAt, patchedAt time.Time
			rm := &fakeRM{
				readOne: func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
					return nil, ackerr.NotFound
				},
				create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
					shutdown()
					shutdownAt = time.Now()
					time.Sleep(time.Second)
					return createdBook(res), nil
				},
			}
			env := newEnv(t, withCR(newBook(managed())), withManager(rm),
				onStatusPatch(func(_ context.Context, _ int, apply func() error) error {
					patchedAt = time.Now()
					return apply()
				}),
			)

			_, err := env.reconcile(parent)

			require.ErrorIs(t, err, ackerr.ReadOneFailedAfterCreate)
			assert.Equal(t, shutdownGracePeriod, patchedAt.Sub(shutdownAt))
			assert.Equal(t, bookARN, *env.stored().metadata("arn"))
		})
	})
}

func TestHandleReconcileError(t *testing.T) {
	inner := errors.New("in progress")
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "books"}, bookName, errors.New("modified"))
	for _, tc := range []struct {
		name     string
		noLatest bool
		err      error
		patchErr error
		// patchErrs, when set, are the results of the status patches in turn.
		patchErrs  []error
		getErr     error
		wantResult ctrlrt.Result
		wantErr    error
		wantPatch  bool
	}{
		{name: "success", wantPatch: true},
		{name: "no latest resource is not patched", noLatest: true},
		{name: "an error is returned", err: inner, wantErr: inner, wantPatch: true},
		{name: "terminal is not requeued", err: ackerr.Terminal, wantPatch: true},
		{name: "terminal is retried until its condition is stored", err: ackerr.Terminal, patchErr: errors.New("etcd unavailable"), wantErr: errors.New("etcd unavailable"), wantPatch: true},
		{name: "a failed patch is retried when nothing else requeues", patchErr: errors.New("etcd unavailable"), wantErr: errors.New("etcd unavailable"), wantPatch: true},
		{name: "a failed patch is left to the requeue", err: requeue.NeededAfter(nil, time.Minute), patchErr: errors.New("etcd unavailable"), wantResult: ctrlrt.Result{RequeueAfter: time.Minute}, wantPatch: true},
		{name: "a CR that is gone is not an error", patchErr: apierrors.NewNotFound(schema.GroupResource{Resource: "books"}, bookName), wantPatch: true},
		{name: "requeue after a delay", err: requeue.NeededAfter(inner, time.Minute), wantResult: ctrlrt.Result{RequeueAfter: time.Minute}, wantPatch: true},
		{name: "requeue after a delay without an error", err: requeue.NeededAfter(nil, time.Minute), wantResult: ctrlrt.Result{RequeueAfter: time.Minute}, wantPatch: true},
		{name: "requeue now", err: requeue.Needed(inner), wantResult: ctrlrt.Result{Requeue: true}, wantPatch: true},
		{name: "requeue now without an error", err: requeue.Needed(nil), wantResult: ctrlrt.Result{Requeue: true}, wantPatch: true},
		{name: "a conflict is retried with the stored version", patchErrs: []error{conflict}, wantPatch: true},
		{name: "a conflict fails when the CR cannot be read again", err: ackerr.Terminal, patchErrs: []error{conflict}, getErr: errors.New("etcd unavailable"), wantErr: errors.New("etcd unavailable"), wantPatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t, withCR(newBook()), onStatusPatch(func(_ context.Context, n int, apply func() error) error {
				if n < len(tc.patchErrs) {
					return tc.patchErrs[n]
				}
				if tc.patchErr != nil {
					return tc.patchErr
				}
				return apply()
			}), onGet(func(context.Context, int) error { return tc.getErr }))
			desired := env.stored()
			var latest acktypes.AWSResource
			if !tc.noLatest {
				l := desired.DeepCopy()
				ackcondition.SetSynced(l, corev1.ConditionTrue, nil, nil)
				latest = l
			}

			result, err := env.r.HandleReconcileError(context.Background(), desired, latest, tc.err)

			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr.Error())
			}
			assert.Equal(t, tc.wantResult, result)
			assert.Equal(t, tc.wantPatch, env.countWrites("status") > 0)
			if tc.wantPatch && tc.patchErr == nil && tc.getErr == nil {
				assert.Equal(t, corev1.ConditionTrue, ackcondition.Synced(env.stored()).Status)
			}
		})
	}
}

func TestGetResyncPeriod(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cfg            ackcfg.Config
		requeueSeconds int
		want           time.Duration
	}{
		{name: "the runtime default", want: defaultResyncPeriod},
		{name: "the controller default", cfg: ackcfg.Config{ReconcileDefaultResyncSeconds: 60}, want: time.Minute},
		{name: "the resource manager's", cfg: ackcfg.Config{ReconcileDefaultResyncSeconds: 60}, requeueSeconds: 120, want: 2 * time.Minute},
		{name: "the resource's", cfg: ackcfg.Config{ReconcileDefaultResyncSeconds: 60, ReconcileResourceResyncSeconds: []string{"Book=180"}}, requeueSeconds: 120, want: 3 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rmf := &fakeFactory{rd: &fakeDescriptor{}, requeueSeconds: tc.requeueSeconds}
			assert.Equal(t, tc.want, getResyncPeriod(rmf, tc.cfg))
		})
	}
}

func TestHandleRequeues(t *testing.T) {
	synced := func(status corev1.ConditionStatus) *ackv1alpha1.Condition {
		return &ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: status}
	}
	other := &ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue}
	for _, tc := range []struct {
		name   string
		latest acktypes.AWSResource
		want   ctrlrt.Result
	}{
		{name: "no resource"},
		{name: "no synced condition", latest: newBook(withConditions(other))},
		{name: "synced is resynced later", latest: newBook(withConditions(other, synced(corev1.ConditionTrue))), want: resynced},
		{name: "not synced is requeued", latest: newBook(withConditions(synced(corev1.ConditionFalse))), want: requeuedNotYet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t)
			_, err := env.r.handleRequeues(context.Background(), tc.latest)
			result, err := env.r.HandleReconcileError(context.Background(), nil, nil, err)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result)
		})
	}
}

func TestReconcilerAccessors(t *testing.T) {
	t.Run("GroupVersionKind", func(t *testing.T) {
		env := newEnv(t)
		assert.Equal(t, &bookGVK, env.r.GroupVersionKind())
		env.r.rd = nil
		assert.Nil(t, env.r.GroupVersionKind())
	})
	t.Run("BindControllerManager needs a resource manager factory", func(t *testing.T) {
		r := &resourceReconciler{}
		assert.Equal(t, ackerr.NilResourceManagerFactory, r.BindControllerManager(nil))
	})
	t.Run("eventFilter ignores updates without both objects", func(t *testing.T) {
		assert.False(t, eventFilter().Update(event.UpdateEvent{ObjectNew: newBook().obj}))
	})
	t.Run("getPatchDocument strips managed fields", func(t *testing.T) {
		base := newBook()
		target := base.DeepCopy().(*fakeResource)
		target.setSpec("title", "dune")
		target.obj.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl"}})
		doc := getPatchDocument(client.MergeFrom(base.obj), target.obj)
		assert.JSONEq(t, `{"metadata":{},"spec":{"title":"dune"}}`, doc)
	})
}
