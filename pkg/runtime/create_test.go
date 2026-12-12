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
	"net/http"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

func TestReconcile_Create(t *testing.T) {
	runReconcileCases(t, []reconcileCase{
		{
			name:           "an unmanaged CR is marked managed, created and read back",
			cr:             newBook(withSpec("title", "dune")),
			rm:             &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne", "Create", "ReadOne"},
			wantConditions: syncedTrue,
			check: func(t *testing.T, env *testEnv) {
				stored := env.stored()
				assert.Equal(t, []string{bookFinalizer}, stored.obj.GetFinalizers())
				assert.Equal(t, bookARN, *stored.metadata("arn"))
				assert.Equal(t, 2, env.rm.count("EnsureTags"), "tags are ensured again once the finalizer is set")
				assert.Equal(t, 1, env.rm.count("ResolveReferences"))
			},
		},
		{
			name:           "a managed CR is created with its tags ensured once",
			cr:             newBook(managed()),
			rm:             &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne", "Create", "ReadOne"},
			wantConditions: syncedTrue,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, 1, env.rm.count("EnsureTags"))
			},
		},
		{
			name:   "ReadOne after Create retries while the resource is not found",
			cr:     newBook(managed()),
			rm:     &fakeRM{readOne: readOneSequence(ackerr.NotFound, ackerr.NotFound, ackerr.NotFound, ackerr.NotFound, ackerr.NotFound)},
			bubble: true,
			// Once to find nothing, once right after Create, four retries.
			wantAWS:        []string{"ReadOne", "Create", "ReadOne", "ReadOne", "ReadOne", "ReadOne", "ReadOne"},
			wantResult:     resynced,
			wantConditions: syncedTrue,
		},
		{
			name: "ReadOne after Create gives up once the backoff runs out",
			cr:   newBook(managed()),
			rm: &fakeRM{readOne: func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
				return nil, ackerr.NotFound
			}},
			bubble:  true,
			wantErr: ackerr.ReadOneFailedAfterCreate.Error(),
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, bookARN, *env.stored().metadata("arn"), "the created resource is recorded")
			},
		},
		{
			name:    "a ReadOne error while waiting after Create is reported",
			cr:      newBook(managed()),
			rm:      &fakeRM{readOne: readOneSequence(ackerr.NotFound, ackerr.NotFound, errors.New("throttled"))},
			bubble:  true,
			wantErr: ackerr.ReadOneFailedAfterCreate.Error() + ": number of attempts: 1: throttled",
		},
		{
			name:           "ReadOne after Create fails",
			cr:             newBook(managed()),
			rm:             &fakeRM{readOne: readOneSequence(ackerr.NotFound, errors.New("throttled"))},
			wantErr:        "throttled",
			wantConditions: syncedUnknown,
		},
		{
			name: "values the Create response sets in the spec are persisted",
			cr:   newBook(managed(), withSpec("title", "dune")),
			rm: &fakeRM{
				readOne: readOneSequence(ackerr.NotFound),
				create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
					created := res.DeepCopy().(*fakeResource)
					created.setSpec("edition", "aws-default")
					return created, nil
				},
			},
			wantResult: resynced,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, "aws-default", env.stored().spec("edition"))
			},
		},
		{
			name: "a post-create error keeps the finalizer and finishes the create",
			cr:   newBook(withSpec("title", "dune")),
			rm: &fakeRM{
				readOne: readOneSequence(ackerr.NotFound),
				create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
					created := res.DeepCopy().(*fakeResource)
					created.setMetadata("arn", bookARN)
					created.setSpec("edition", "aws-default")
					return created, ackerr.WrapPostCreateError(apiErr)
				},
			},
			wantErr: "post-create failure",
			wantAWS: []string{"ReadOne", "Create", "ReadOne"},
			check: func(t *testing.T, env *testEnv) {
				stored := env.stored()
				assert.Equal(t, []string{bookFinalizer}, stored.obj.GetFinalizers())
				assert.Equal(t, bookARN, *stored.metadata("arn"))
				assert.Equal(t, "aws-default", stored.spec("edition"))
			},
		},
		{
			name: "an AWS error from Create releases the CR, so it can be adopted later",
			cr:   newBook(withSpec("title", "dune")),
			rm: &fakeRM{create: func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
				return nil, apiErr
			}},
			wantErr: "AccessDeniedException",
			wantAWS: []string{"ReadOne", "Create"},
			check: func(t *testing.T, env *testEnv) {
				assert.Empty(t, env.stored().obj.GetFinalizers())
			},
		},
		{
			name: "another error from Create keeps the finalizer",
			cr:   newBook(),
			rm: &fakeRM{create: func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
				return nil, requeue.NeededAfter(errors.New("still creating"), time.Second)
			}},
			wantResult: ctrlrt.Result{RequeueAfter: time.Second},
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, []string{bookFinalizer}, env.stored().obj.GetFinalizers())
			},
		},
		{
			name: "marking the CR managed fails",
			cr:   newBook(),
			opts: []envOption{onSpecPatch(func(func() error) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "books"}, bookName, errors.New("modified"))
			})},
			wantErr: "modified",
			wantAWS: []string{"ReadOne"},
		},
		{
			name: "ensuring tags fails once the CR is managed",
			cr:   newBook(),
			rm: &fakeRM{ensureTags: func(res acktypes.AWSResource) error {
				if (&fakeDescriptor{}).IsManaged(res) {
					return errors.New("tags")
				}
				return nil
			}},
			wantErr:        "tags",
			wantAWS:        []string{"ReadOne"},
			wantConditions: recoverable,
		},
		{
			name: "persisting the spec after Create fails",
			cr:   newBook(managed()),
			rm: &fakeRM{
				readOne: readOneSequence(ackerr.NotFound),
				create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
					created := res.DeepCopy().(*fakeResource)
					created.setSpec("edition", "aws-default")
					return created, nil
				},
			},
			opts: []envOption{onSpecPatch(func(func() error) error {
				return errors.New("etcd unavailable")
			})},
			wantErr: "etcd unavailable",
		},
		{
			name:       "patches are logged at debug level",
			cr:         newBook(),
			rm:         &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			opts:       []envOption{withDebugLogs()},
			wantResult: resynced,
		},
	})
}

// The status is patched with what Create returned before ReadOne, which may
// retry for a while: a controller stopped from then on leaves the resource's
// identifiers on the CR, and the next reconcile finds it instead of creating
// it again.
func TestCreateResource_StatusPatchAfterCreate(t *testing.T) {
	timeout := apierrors.NewTimeoutError("request did not complete within requested timeout", 0)
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "books"}, bookName, errors.New("denied"))
	for _, tc := range []struct {
		name string
		// The result of each attempt of the status patch; later ones succeed.
		patchErrs []error
		timeout   time.Duration
		backoff   *wait.Backoff
		want      []string
	}{
		{
			name: "patched",
			want: []string{"Create", "status patch", "ReadOne"},
		},
		{
			name:      "transient errors are retried",
			patchErrs: []error{apierrors.NewServiceUnavailable("etcdserver: request timed out"), apierrors.NewTooManyRequests("slow down", 1)},
			want:      []string{"Create", "status patch", "status patch", "status patch", "ReadOne"},
		},
		{
			// A timeout does not tell whether the patch was applied, so the CR
			// is read again.
			name:      "retries stop at the deadline, also while waiting",
			patchErrs: []error{apierrors.NewServerTimeout(schema.GroupResource{Resource: "books"}, "patch", 1)},
			timeout:   50 * time.Millisecond,
			backoff:   &wait.Backoff{Steps: 5, Duration: 5 * time.Second},
			want:      []string{"Create", "status patch", "read", "ReadOne"},
		},
		{
			// A 4xx shows the patch was not applied, so the CR is not read again.
			name:      "other errors are not retried",
			patchErrs: []error{forbidden},
			want:      []string{"Create", "status patch", "ReadOne"},
		},
		{
			name:      "an attempt that may have been applied counts after a rejected one",
			patchErrs: []error{timeout, forbidden},
			want:      []string{"Create", "status patch", "status patch", "read", "ReadOne"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				if tc.timeout != 0 {
					defer func(d time.Duration) { statusAfterCreateTimeout = d }(statusAfterCreateTimeout)
					statusAfterCreateTimeout = tc.timeout
				}
				if tc.backoff != nil {
					defer func(b wait.Backoff) { statusAfterCreateBackoff = b }(statusAfterCreateBackoff)
					statusAfterCreateBackoff = *tc.backoff
				}
				var events []string
				rm := &fakeRM{
					readOne: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
						events = append(events, "ReadOne")
						return res.DeepCopy(), nil
					},
					create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
						events = append(events, "Create")
						return createdBook(res), nil
					},
				}
				env := newEnv(t, withCR(newBook(managed())), withManager(rm),
					onStatusPatch(func(_ context.Context, n int, apply func() error) error {
						events = append(events, "status patch")
						if n < len(tc.patchErrs) {
							return tc.patchErrs[n]
						}
						return apply()
					}),
					onGet(func(context.Context, int) error {
						events = append(events, "read")
						return apierrors.NewServiceUnavailable("etcdserver: leader changed")
					}),
				)
				desired := env.stored()
				start := time.Now()

				_, err := env.r.createResource(context.Background(), rm, desired, desired)

				require.NoError(t, err)
				assert.Equal(t, tc.want, events)
				if tc.timeout != 0 {
					assert.Equal(t, tc.timeout, time.Since(start))
				}
			})
		})
	}
}

// The status patch right after Create is not canceled with the reconcile's
// context, and still retries once it is: a shutdown is when it matters most.
func TestCreateResource_StatusPatchAfterCreateOutlivesTheReconcile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var patchCtxErrs []error
	rm := &fakeRM{readOne: readOneReturns()}
	rm.create = func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
		cancel()
		return res.DeepCopy(), nil
	}
	env := newEnv(t, withCR(newBook(managed())), withManager(rm),
		onStatusPatch(func(ctx context.Context, n int, apply func() error) error {
			patchCtxErrs = append(patchCtxErrs, ctx.Err())
			if n == 0 {
				return apierrors.NewServiceUnavailable("etcdserver: leader changed")
			}
			return apply()
		}),
	)
	desired := env.stored()

	_, err := env.r.createResource(ctx, rm, desired, desired)

	require.NoError(t, err)
	assert.Equal(t, []error{nil, nil}, patchCtxErrs)
}

// statusAfterCreateTimeout also cuts the attempt in flight.
func TestCreateResource_StatusPatchAfterCreateCutsTheAttemptInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer func(d time.Duration) { statusAfterCreateTimeout = d }(statusAfterCreateTimeout)
		statusAfterCreateTimeout = 50 * time.Millisecond
		var patchErr error
		attempts := 0
		rm := &fakeRM{readOne: readOneReturns()}
		env := newEnv(t, withCR(newBook(managed())), withManager(rm),
			onStatusPatch(func(ctx context.Context, _ int, _ func() error) error {
				attempts++
				select {
				case <-ctx.Done():
					patchErr = ctx.Err()
				case <-time.After(5 * time.Second):
				}
				// Reported as applied, so that the CR is not read again.
				return nil
			}),
		)
		desired := env.stored()
		start := time.Now()

		_, err := env.r.createResource(context.Background(), rm, desired, desired)

		require.NoError(t, err)
		assert.Equal(t, 1, attempts)
		assert.ErrorIs(t, patchErr, context.DeadlineExceeded)
		assert.Equal(t, 50*time.Millisecond, time.Since(start))
	})
}

// The CR must end up with what ReadOne reported, whatever came of the status
// patch right after Create: the status patch at the end of the reconcile is
// computed from the status that the API server holds by then, or, when that
// is not known, writes every field.
//
// The CR's status still describes a resource deleted outside of ACK, as
// available with a maintenance scheduled. Create reports the new one as
// pending, and ReadOne, right after, as available, with no maintenance.
func TestReconcile_RecreatedResourceStatus(t *testing.T) {
	timeout := apierrors.NewTimeoutError("request did not complete within requested timeout", 0)
	// What client-go returns for a request cut at the deadline of its context.
	deadline := &url.Error{Op: "Patch", URL: "https://kubernetes/status", Err: context.DeadlineExceeded}
	readErr := apierrors.NewServiceUnavailable("etcdserver: leader changed")
	for _, tc := range []struct {
		name    string
		applied bool
		err     error
		readErr error
		// Without the status that the API server holds, the patch at the end
		// of the reconcile leaves a field that ReadOne no longer returns.
		keepsMaintenance bool
	}{
		{name: "patched", applied: true},
		{name: "applied, then a timeout", applied: true, err: timeout},
		{name: "applied, then a timeout, and the read fails", applied: true, err: timeout, readErr: readErr},
		{name: "not applied, then a timeout", err: timeout},
		{name: "not applied, then a timeout, and the read fails", err: timeout, readErr: readErr, keepsMaintenance: true},
		// The deadline has passed, so the read fails too.
		{name: "applied, then cut at the deadline", applied: true, err: deadline, readErr: readErr},
		{name: "not applied, then cut at the deadline", err: deadline, readErr: readErr, keepsMaintenance: true},
		{name: "rejected", err: apierrors.NewInvalid(schema.GroupKind{Kind: "Book"}, bookName, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One attempt, so the error is the patch's outcome.
			defer func(b wait.Backoff) { statusAfterCreateBackoff = b }(statusAfterCreateBackoff)
			statusAfterCreateBackoff = wait.Backoff{Steps: 1}

			cr := newBook(managed(),
				withStatus("id", "old"), withStatus("state", "available"), withStatus("maintenance", "scheduled"),
				withConditions(&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue}),
			)
			setStatus := func(res acktypes.AWSResource, status map[string]interface{}) acktypes.AWSResource {
				r := res.DeepCopy().(*fakeResource)
				r.obj.Object["status"] = status
				return r
			}
			rm := &fakeRM{
				// The resource has references, so Sync works on a copy of the CR.
				resolveRefs: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, bool, error) {
					return res.DeepCopy(), true, nil
				},
				create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
					created := setStatus(res, map[string]interface{}{"id": "new", "state": "pending"})
					// The CR keeps the conditions of the previous reconcile until
					// the end of this one.
					created.ReplaceConditions([]*ackv1alpha1.Condition{{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionFalse}})
					return created, nil
				},
			}
			rm.readOne = func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				if rm.count("Create") == 0 {
					return nil, ackerr.NotFound
				}
				observed := setStatus(res, map[string]interface{}{"id": "new", "state": "available"})
				observed.ReplaceConditions(nil)
				return observed, nil
			}
			env := newEnv(t, withCR(cr), withManager(rm),
				onStatusPatch(func(_ context.Context, n int, apply func() error) error {
					if n > 0 {
						return apply()
					}
					if tc.applied {
						if err := apply(); err != nil {
							return err
						}
					}
					return tc.err
				}),
				onGet(func(_ context.Context, n int) error {
					if n > 0 {
						return tc.readErr
					}
					return nil
				}),
			)

			_, err := env.reconcile(context.Background())

			require.NoError(t, err)
			require.Len(t, env.statusPatches, 2)
			assert.Equal(t, map[string]interface{}{"id": "new", "state": "pending", "maintenance": nil}, env.statusPatches[0],
				"the patch right after Create writes what Create returned, without conditions")
			stored := env.stored()
			assert.Equal(t, "new", stored.status("id"))
			assert.Equal(t, "available", stored.status("state"))
			if tc.keepsMaintenance {
				assert.Equal(t, "scheduled", stored.status("maintenance"))
			} else {
				assert.Nil(t, stored.status("maintenance"))
			}
			assert.Equal(t, corev1.ConditionTrue, ackcondition.Synced(stored).Status)
		})
	}
}

func TestCreateRejected(t *testing.T) {
	withStatus := func(code int, err error) error {
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}}, Err: err}
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "a client fault", err: &smithy.GenericAPIError{Code: "ValidationException", Fault: smithy.FaultClient}, want: true},
		{name: "an unmodeled error", err: apiErr, want: true},
		{name: "a 4xx response", err: withStatus(http.StatusBadRequest, apiErr), want: true},
		{name: "a server fault", err: &smithy.GenericAPIError{Code: "InternalFailure", Fault: smithy.FaultServer}},
		{name: "a 5xx response", err: withStatus(http.StatusServiceUnavailable, apiErr)},
		{name: "a 429 response", err: withStatus(http.StatusTooManyRequests, apiErr)},
		{name: "a throttle", err: &smithy.GenericAPIError{Code: "ThrottlingException"}},
		{name: "a timeout", err: &smithy.GenericAPIError{Code: "RequestTimeout"}},
		{name: "a requeue", err: requeue.NeededAfter(apiErr, time.Minute)},
		{name: "not an AWS error", err: errors.New("boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, createRejected(tc.err))
		})
	}
}
