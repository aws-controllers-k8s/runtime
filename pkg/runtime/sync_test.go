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

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// The resource manager may mutate what it is given, so Create and Update get
// a copy of desired, which stays a record of what the user declared.
func TestSync_HandsCopiesToTheResourceManager(t *testing.T) {
	t.Run("Create", func(t *testing.T) {
		var got acktypes.AWSResource
		rm := &fakeRM{readOne: readOneSequence(ackerr.NotFound)}
		rm.create = func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
			got = res
			return res, nil
		}
		env := newEnv(t, withCR(newBook(managed())), withManager(rm))
		desired := env.stored()

		_, err := env.sync(desired)

		require.NoError(t, err)
		require.NotNil(t, got)
		assert.NotSame(t, acktypes.AWSResource(desired), got)
	})
	t.Run("Update", func(t *testing.T) {
		var got acktypes.AWSResource
		rm := &fakeRM{readOne: readOneReturns(withSpec("title", "old"))}
		rm.update = func(_ context.Context, desired, _ acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
			got = desired
			return desired, nil
		}
		env := newEnv(t, withCR(newBook(managed(), withSpec("title", "dune"))), withManager(rm))
		desired := env.stored()

		latest, err := env.sync(desired)

		require.NoError(t, err)
		require.NotNil(t, got)
		assert.NotSame(t, acktypes.AWSResource(desired), got)
		assert.NotSame(t, desired, latest)
	})
}

// A resource manager that implements ReferenceEnsurer restores, onto what
// Create and Update return, the references the API response dropped, taking
// them from desired.
func TestSync_EnsureReferences(t *testing.T) {
	declared := withSpec("shelfRef", "declared")
	dropRef := func(res acktypes.AWSResource) *fakeResource {
		r := res.DeepCopy().(*fakeResource)
		unstructuredRemoveSpec(r, "shelfRef")
		return r
	}
	for _, tc := range []struct {
		name    string
		cr      *fakeResource
		rm      *fakeRM
		wantErr bool
		// wantEnsures is the number of times references are restored.
		wantEnsures int
		// wantRef is the reference on the resource Sync returns, when set.
		wantRef string
	}{
		{
			name: "after Create",
			cr:   newBook(managed(), declared),
			rm: &fakeRM{readOne: readOneSequence(ackerr.NotFound), create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				return dropRef(res), nil
			}},
			wantEnsures: 1,
			wantRef:     "declared",
		},
		{
			// Many managers return the resource with a requeue while an
			// asynchronous create is in flight.
			name: "after a Create error",
			cr:   newBook(managed(), declared),
			rm: &fakeRM{create: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				return dropRef(res), requeue.NeededAfter(errors.New("creating"), time.Second)
			}},
			wantErr:     true,
			wantEnsures: 1,
			wantRef:     "declared",
		},
		{
			name: "after Update",
			cr:   newBook(managed(), declared, withSpec("title", "dune")),
			rm: &fakeRM{readOne: readOneReturns(withSpec("title", "old")), update: func(_ context.Context, desired, _ acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
				return dropRef(desired), nil
			}},
			wantEnsures: 1,
			wantRef:     "declared",
		},
		{
			name: "after an Update error",
			cr:   newBook(managed(), declared, withSpec("title", "dune")),
			rm: &fakeRM{readOne: readOneReturns(withSpec("title", "old")), update: func(_ context.Context, desired, _ acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
				return dropRef(desired), apiErr
			}},
			wantErr:     true,
			wantEnsures: 1,
			wantRef:     "declared",
		},
		{
			name: "not on a nil Update result",
			cr:   newBook(managed(), declared, withSpec("title", "dune")),
			rm: &fakeRM{readOne: readOneReturns(withSpec("title", "old")), update: func(context.Context, acktypes.AWSResource, acktypes.AWSResource, *ackcompare.Delta) (acktypes.AWSResource, error) {
				return nil, apiErr
			}},
			wantErr: true,
		},
		{
			// Its patch base is the observed resource, which has no references.
			name: "not after late initialization",
			cr:   newBook(managed(), declared),
			rm: &fakeRM{readOne: readOneReturns(), lateInit: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				li := res.DeepCopy().(*fakeResource)
				li.setSpec("edition", "1")
				return li, nil
			}},
		},
		{
			// The spec of an adopted resource comes from AWS.
			name: "not on adopt",
			cr:   newBook(declared, withAnnotations(ackv1alpha1.AnnotationAdoptionPolicy, "adopt", ackv1alpha1.AnnotationAdoptionFields, `{"arn":"`+bookARN+`"}`)),
			rm: &fakeRM{readOne: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				return dropRef(res), nil
			}},
		},
		{
			// Nothing is patched against desired on adopt-or-create.
			name:    "not on adopt-or-create",
			cr:      newBook(declared, withAnnotations(ackv1alpha1.AnnotationAdoptionPolicy, "adopt-or-create", ackv1alpha1.AnnotationAdoptionFields, `{"arn":"`+bookARN+`"}`)),
			rm:      &fakeRM{readOne: readOneReturns()},
			wantErr: true,
			wantRef: "declared",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			em := &ensuringManager{fakeRM: tc.rm, ensure: func(desired, latest acktypes.AWSResource) acktypes.AWSResource {
				restored := latest.DeepCopy().(*fakeResource)
				restored.setSpec("shelfRef", desired.(*fakeResource).spec("shelfRef"))
				return restored
			}}
			env := newEnv(t, withCR(tc.cr), withManager(em))

			latest, err := env.sync(env.stored())

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantEnsures, tc.rm.count("EnsureReferences"))
			if tc.wantRef != "" {
				require.NotNil(t, latest)
				assert.Equal(t, tc.wantRef, latest.spec("shelfRef"))
			}
			if stored := env.stored(); !tc.wantErr && tc.wantEnsures > 0 {
				assert.Equal(t, "declared", stored.spec("shelfRef"), "the reference is not removed from the CR")
			}
		})
	}
}

func TestReconcile_ReadOnly(t *testing.T) {
	readOnly := withAnnotations(ackv1alpha1.AnnotationReadOnly, "true")
	runReconcileCases(t, []reconcileCase{
		{
			name:           "a read-only resource is only read",
			cr:             newBook(withARN(bookARN), readOnly, withSpec("title", "dune")),
			rm:             &fakeRM{readOne: readOneReturns(withSpec("title", "changed in AWS"))},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne"},
			wantConditions: syncedTrue,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, 0, env.rm.count("EnsureTags"))
				assert.Equal(t, 0, env.rm.count("LateInitialize"))
				assert.Equal(t, 0, env.countWrites("spec"))
			},
		},
		{
			name:           "a read-only resource that is not found is recoverable",
			cr:             newBook(readOnly),
			wantResult:     requeuedNotYet,
			wantAWS:        []string{"ReadOne"},
			wantConditions: recoverable,
		},
		{
			name:       "the read-only annotation is ignored when the feature is off",
			cr:         newBook(managed(), readOnly),
			rm:         &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			opts:       []envOption{withoutFeatureGates(featuregate.ReadOnlyResources)},
			wantResult: resynced,
			wantAWS:    []string{"ReadOne", "Create", "ReadOne"},
		},
	})
}

func TestReconcile_ManagerReturnsNothing(t *testing.T) {
	none := func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) { return nil, nil }
	runReconcileCases(t, []reconcileCase{
		{
			name:           "ReadOne",
			cr:             newBook(managed(), withARN(bookARN), wasSynced()),
			rm:             &fakeRM{readOne: none},
			wantErr:        "resource manager ReadOne returned no resource and no error",
			wantConditions: recoverable,
		},
		{
			name:           "Create",
			cr:             newBook(),
			rm:             &fakeRM{create: none},
			wantErr:        "resource manager Create returned no resource and no error",
			wantConditions: recoverable,
			check: func(t *testing.T, env *testEnv) {
				assert.Contains(t, env.stored().obj.GetFinalizers(), bookFinalizer, "the resource may exist, so it stays managed")
			},
		},
		{
			name: "Update",
			cr:   newBook(managed(), withARN(bookARN), withSpec("title", "dune")),
			rm: &fakeRM{readOne: readOneReturns(withSpec("title", "old")), update: func(context.Context, acktypes.AWSResource, acktypes.AWSResource, *ackcompare.Delta) (acktypes.AWSResource, error) {
				return nil, nil
			}},
			wantErr:        "resource manager Update returned no resource and no error",
			wantConditions: recoverable,
		},
		{
			name:           "LateInitialize",
			cr:             newBook(managed(), withARN(bookARN)),
			rm:             &fakeRM{readOne: readOneReturns(), lateInit: none},
			wantErr:        "resource manager LateInitialize returned no resource and no error",
			wantConditions: recoverable,
		},
	})
}
