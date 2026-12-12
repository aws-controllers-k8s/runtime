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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

func TestReconcile_Delete(t *testing.T) {
	deleting := func(opts ...bookOption) *fakeResource {
		return newBook(append([]bookOption{managed(), beingDeleted(), withARN(bookARN), withSpec("title", "dune")}, opts...)...)
	}
	deletePolicy := withConfig(func(c *ackcfg.Config) { c.DeletionPolicy = ackv1alpha1.DeletionPolicyDelete })
	gone := func(t *testing.T, env *testEnv) {
		assert.Nil(t, env.stored(), "the finalizer is removed, so the CR is deleted")
	}
	preDelete := func(delta *ackcompare.Delta) envOption {
		return withDescriptor(&fakePreDeleteDescriptor{
			deltaForPreDelete: func(desired, observed acktypes.AWSResource) (*ackcompare.Delta, acktypes.AWSResource) {
				m := observed.DeepCopy().(*fakeResource)
				m.setSpec("deletionProtection", false)
				return delta, m
			},
		})
	}
	protectionDelta := ackcompare.NewDelta()
	protectionDelta.Add("Spec.deletionProtection", false, true)

	runReconcileCases(t, []reconcileCase{
		{
			name:    "the resource is deleted in AWS and the CR is released",
			cr:      deleting(),
			rm:      &fakeRM{readOne: readOneReturns()},
			opts:    []envOption{deletePolicy},
			wantAWS: []string{"ReadOne", "Delete"},
			check:   gone,
		},
		{
			name:    "a resource already gone from AWS releases the CR",
			cr:      deleting(),
			opts:    []envOption{deletePolicy},
			wantAWS: []string{"ReadOne"},
			check:   gone,
		},
		{
			name: "a ReadOne error keeps the CR and is reported",
			cr:   deleting(wasSynced()),
			rm: &fakeRM{readOne: func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
				return nil, errors.New("throttled")
			}},
			opts:           []envOption{deletePolicy},
			wantErr:        "throttled",
			wantAWS:        []string{"ReadOne"},
			wantConditions: recoverable,
		},
		{
			// CloudFront disables a distribution before deleting it.
			name: "a delete in progress persists only what Delete changed and requeues",
			cr:   deleting(),
			rm: &fakeRM{
				readOne: readOneReturns(withSpec("title", "changed in AWS")),
				delete: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
					res.(*fakeResource).setSpec("enabled", false)
					return res, requeue.NeededAfter(errors.New("disabling"), 10*time.Second)
				},
			},
			opts:       []envOption{deletePolicy},
			wantResult: ctrlrt.Result{RequeueAfter: 10 * time.Second},
			check: func(t *testing.T, env *testEnv) {
				stored := env.stored()
				assert.Equal(t, false, stored.spec("enabled"))
				assert.Equal(t, "dune", stored.spec("title"), "the observed spec is not written over the user's")
				assert.Equal(t, []string{bookFinalizer}, stored.obj.GetFinalizers())
			},
		},
		{
			name: "a Delete that returns the resource releases the CR",
			cr:   deleting(),
			rm: &fakeRM{readOne: readOneReturns(), delete: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				return res, nil
			}},
			opts:  []envOption{deletePolicy},
			check: gone,
		},
		{
			name: "a failed Delete does not write the observed spec over the user's",
			cr:   deleting(),
			rm: &fakeRM{
				readOne: readOneReturns(withSpec("title", "changed in AWS")),
				delete: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
					return res, apiErr
				},
			},
			opts:    []envOption{deletePolicy},
			wantErr: "AccessDeniedException",
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, "dune", env.stored().spec("title"))
				assert.Zero(t, env.countWrites("spec"))
			},
		},
		{
			name: "a Delete error keeps the CR and is reported",
			cr:   deleting(wasSynced()),
			rm: &fakeRM{readOne: readOneReturns(), delete: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				return nil, apiErr
			}},
			opts:           []envOption{deletePolicy},
			wantErr:        "AccessDeniedException",
			wantConditions: recoverable,
			check: func(t *testing.T, env *testEnv) {
				assert.NotNil(t, env.stored())
			},
		},
		{
			name: "a terminal Delete error is retried slowly",
			cr:   deleting(wasSynced()),
			rm: &fakeRM{readOne: readOneReturns(), delete: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				return ackcondition.WithTerminalCondition(res, errors.New("deletion protection is on")), ackerr.Terminal
			}},
			opts:       []envOption{deletePolicy},
			wantResult: ctrlrt.Result{RequeueAfter: deleteTerminalRequeueDelay},
			wantAWS:    []string{"ReadOne", "Delete"},
			wantConditions: map[string]string{
				string(ackv1alpha1.ConditionTypeTerminal):       "True",
				string(ackv1alpha1.ConditionTypeResourceSynced): "False",
				string(ackv1alpha1.ConditionTypeReady):          "False",
			},
		},
		{
			name:    "the retain policy releases the CR without deleting the resource",
			cr:      deleting(),
			wantAWS: []string{},
			check:   gone,
		},
		{
			name:    "a retain annotation overrides the controller's delete policy",
			cr:      deleting(withAnnotations(ackv1alpha1.AnnotationDeletionPolicy, "retain")),
			opts:    []envOption{deletePolicy},
			wantAWS: []string{},
			check:   gone,
		},
		{
			name:    "a read-only resource is never deleted",
			cr:      deleting(withAnnotations(ackv1alpha1.AnnotationReadOnly, "true")),
			opts:    []envOption{deletePolicy},
			wantAWS: []string{},
			check:   gone,
		},
		{
			name: "a retained resource whose finalizer cannot be removed is reported",
			cr:   deleting(),
			opts: []envOption{onSpecPatch(func(func() error) error {
				return errors.New("etcd unavailable")
			})},
			wantErr: "etcd unavailable",
		},
		{
			name: "an unmanaged CR is left to be deleted",
			cr: func() *fakeResource {
				r := newBook(beingDeleted())
				r.obj.SetFinalizers([]string{"other"})
				return r
			}(),
			opts:    []envOption{deletePolicy},
			wantAWS: []string{},
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, []string{"other"}, env.stored().obj.GetFinalizers())
			},
		},
		{
			name:    "pre-delete sync updates the fields that block the delete first",
			cr:      deleting(withSpec("deletionProtection", false)),
			rm:      &fakeRM{readOne: readOneReturns(withSpec("deletionProtection", true))},
			opts:    []envOption{deletePolicy, preDelete(protectionDelta)},
			wantAWS: []string{"ReadOne", "Update", "Delete"},
			check:   gone,
		},
		{
			name:    "pre-delete sync with no difference only deletes",
			cr:      deleting(),
			rm:      &fakeRM{readOne: readOneReturns()},
			opts:    []envOption{deletePolicy, preDelete(ackcompare.NewDelta())},
			wantAWS: []string{"ReadOne", "Delete"},
			check:   gone,
		},
		{
			name: "a failed pre-delete update stops the delete",
			cr:   deleting(withSpec("deletionProtection", false)),
			rm: &fakeRM{
				readOne: readOneReturns(withSpec("deletionProtection", true)),
				update: func(context.Context, acktypes.AWSResource, acktypes.AWSResource, *ackcompare.Delta) (acktypes.AWSResource, error) {
					return nil, apiErr
				},
			},
			opts:    []envOption{deletePolicy, preDelete(protectionDelta)},
			wantErr: "AccessDeniedException",
			wantAWS: []string{"ReadOne", "Update"},
		},
	})
}

func TestPreDeleteSync_UpdatesMergedResource(t *testing.T) {
	observed := newBook(withSpec("deletionProtection", true))
	desired := newBook(withSpec("deletionProtection", false))
	m := observed.DeepCopy()
	delta := ackcompare.NewDelta()
	delta.Add("Spec.deletionProtection", false, true)
	var gotDesired, gotLatest acktypes.AWSResource
	var gotDelta *ackcompare.Delta
	rm := &fakeRM{update: func(_ context.Context, desired, latest acktypes.AWSResource, d *ackcompare.Delta) (acktypes.AWSResource, error) {
		gotDesired, gotLatest, gotDelta = desired, latest, d
		return desired, nil
	}}
	env := newEnv(t, withManager(rm), withDescriptor(&fakePreDeleteDescriptor{
		deltaForPreDelete: func(a, b acktypes.AWSResource) (*ackcompare.Delta, acktypes.AWSResource) {
			assert.Same(t, acktypes.AWSResource(desired), a)
			assert.Same(t, acktypes.AWSResource(observed), b)
			return delta, m
		},
	}))

	updated, err := env.r.preDeleteSync(context.Background(), rm, desired, observed)

	require.NoError(t, err)
	assert.Same(t, m, gotDesired, "only the fields of the pre-delete delta change")
	assert.Same(t, acktypes.AWSResource(observed), gotLatest)
	assert.Same(t, delta, gotDelta)
	assert.Same(t, m, updated)
}
