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
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

func TestReconcile_Update(t *testing.T) {
	observedTitle := readOneReturns(withSpec("title", "old"))
	runReconcileCases(t, []reconcileCase{
		{
			name:           "a spec difference is updated",
			cr:             newBook(managed(), withARN(bookARN), withSpec("title", "dune")),
			rm:             &fakeRM{readOne: observedTitle},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne", "Update"},
			wantConditions: syncedTrue,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, 0, env.countWrites("spec"), "nothing changed in the spec")
			},
		},
		{
			name:           "no difference is not updated",
			cr:             newBook(managed(), withARN(bookARN)),
			rm:             &fakeRM{readOne: readOneReturns()},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne"},
			wantConditions: syncedTrue,
		},
		{
			name: "an unsynced resource is requeued",
			cr:   newBook(managed(), withARN(bookARN)),
			rm: &fakeRM{readOne: readOneReturns(), isSynced: func(context.Context, acktypes.AWSResource) (bool, error) {
				return false, nil
			}},
			wantResult:     requeuedNotYet,
			wantConditions: syncedFalse,
		},
		{
			name: "an IsSynced error is the reason the resource is not synced",
			cr:   newBook(managed(), withARN(bookARN)),
			rm: &fakeRM{readOne: readOneReturns(), isSynced: func(context.Context, acktypes.AWSResource) (bool, error) {
				return false, errors.New("cannot tell")
			}},
			wantResult:     requeuedNotYet,
			wantConditions: syncedFalse,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, "cannot tell", *ackcondition.Synced(env.stored()).Reason)
			},
		},
		{
			name: "values Update sets in the spec and metadata are persisted",
			cr:   newBook(managed(), withARN(bookARN), withSpec("title", "dune")),
			rm: &fakeRM{readOne: observedTitle, update: func(_ context.Context, desired, _ acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
				updated := desired.DeepCopy().(*fakeResource)
				updated.setSpec("edition", "2")
				updated.obj.SetLabels(map[string]string{"updated": "true"})
				return updated, nil
			}},
			wantResult: resynced,
			check: func(t *testing.T, env *testEnv) {
				stored := env.stored()
				assert.Equal(t, "2", stored.spec("edition"))
				assert.Equal(t, map[string]string{"updated": "true"}, stored.obj.GetLabels())
			},
		},
		{
			// Several hand-written updates return the object they are given.
			name: "a status set by an Update that returns its input is persisted",
			cr:   newBook(managed(), withARN(bookARN), withSpec("title", "dune")),
			rm: &fakeRM{readOne: observedTitle, update: func(_ context.Context, desired, _ acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
				withStatus("state", "updating")(desired.(*fakeResource))
				return desired, nil
			}},
			wantResult: resynced,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, "updating", env.stored().status("state"))
			},
		},
		{
			name: "an adopted resource keeps its adopted annotation",
			cr:   newBook(managed(), withARN(bookARN), withSpec("title", "dune"), withAnnotations(ackv1alpha1.AnnotationAdopted, "true")),
			rm: &fakeRM{readOne: observedTitle, update: func(_ context.Context, desired, _ acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
				updated := desired.DeepCopy().(*fakeResource)
				updated.obj.SetAnnotations(nil)
				return updated, nil
			}},
			wantResult: resynced,
			check: func(t *testing.T, env *testEnv) {
				assert.True(t, IsAdopted(env.stored()))
			},
		},
		{
			name: "an Update error is reported",
			cr:   newBook(managed(), withARN(bookARN), withSpec("title", "dune")),
			rm: &fakeRM{readOne: observedTitle, update: func(_ context.Context, _, latest acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
				return latest, apiErr
			}},
			wantErr:        "AccessDeniedException",
			wantConditions: syncedUnknown,
		},
		{
			name: "an Update in progress is requeued",
			cr:   newBook(managed(), withARN(bookARN), withSpec("title", "dune")),
			rm: &fakeRM{readOne: observedTitle, update: func(context.Context, acktypes.AWSResource, acktypes.AWSResource, *ackcompare.Delta) (acktypes.AWSResource, error) {
				return nil, requeue.NeededAfter(errors.New("updating"), 5*time.Second)
			}},
			wantResult: ctrlrt.Result{RequeueAfter: 5 * time.Second},
		},
		{
			name: "persisting the spec after Update fails",
			cr:   newBook(managed(), withARN(bookARN), withSpec("title", "dune")),
			rm: &fakeRM{readOne: observedTitle, update: func(_ context.Context, desired, _ acktypes.AWSResource, _ *ackcompare.Delta) (acktypes.AWSResource, error) {
				updated := desired.DeepCopy().(*fakeResource)
				updated.setSpec("edition", "2")
				return updated, nil
			}},
			opts:    []envOption{onSpecPatch(func(func() error) error { return errors.New("etcd unavailable") })},
			wantErr: "etcd unavailable",
		},
		{
			name: "a resource that exists but is not managed is terminal",
			cr:   newBook(withARN(bookARN), withSpec("title", "dune")),
			rm:   &fakeRM{readOne: observedTitle},
			wantConditions: map[string]string{
				string(ackv1alpha1.ConditionTypeTerminal):       "True",
				string(ackv1alpha1.ConditionTypeResourceSynced): "False",
				string(ackv1alpha1.ConditionTypeReady):          "False",
			},
			wantAWS: []string{"ReadOne"},
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, ackcondition.NotManagedMessage, *ackcondition.Terminal(env.stored()).Message)
				assert.Equal(t, 0, env.rm.count("LateInitialize"))
			},
		},
		{
			name: "a ReadOne error is reported",
			cr:   newBook(managed(), withARN(bookARN), wasSynced()),
			rm: &fakeRM{readOne: func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
				return nil, errors.New("throttled")
			}},
			wantErr:        "throttled",
			wantAWS:        []string{"ReadOne"},
			wantConditions: recoverable,
		},
	})
}

func TestReconcile_ReferencesAndTags(t *testing.T) {
	refErr := func(err error) func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, bool, error) {
		return func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, bool, error) {
			return res, true, err
		}
	}
	runReconcileCases(t, []reconcileCase{
		{
			name:       "resolved references are reported",
			cr:         newBook(managed(), withARN(bookARN)),
			rm:         &fakeRM{readOne: readOneReturns(), resolveRefs: refErr(nil)},
			wantResult: resynced,
			wantConditions: merged(syncedTrue, map[string]string{
				string(ackv1alpha1.ConditionTypeReferencesResolved): "True",
			}),
		},
		{
			name:    "a reference that cannot be resolved stops the reconcile",
			cr:      newBook(managed(), withARN(bookARN), wasSynced()),
			rm:      &fakeRM{resolveRefs: refErr(errors.New("referenced Shelf not found"))},
			wantErr: "referenced Shelf not found",
			wantAWS: []string{},
			wantConditions: merged(syncedUnknown, map[string]string{
				string(ackv1alpha1.ConditionTypeReferencesResolved): "Unknown",
			}),
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, 0, env.rm.count("EnsureTags"))
			},
		},
		{
			name:    "a cross-namespace reference is rejected",
			cr:      newBook(managed(), withARN(bookARN)),
			rm:      &fakeRM{resolveRefs: refErr(ackerr.ResourceReferenceCrossNamespaceNotAllowedFor(bookNamespace, "other-ns", "my-ref"))},
			wantErr: ackerr.ResourceReferenceCrossNamespaceNotAllowed.Error(),
			wantAWS: []string{},
			wantConditions: merged(syncedUnknown, map[string]string{
				string(ackv1alpha1.ConditionTypeReferencesResolved): "False",
			}),
		},
		{
			name:       "an adopted resource is read even when its references cannot be resolved",
			cr:         newBook(withAnnotations(ackv1alpha1.AnnotationAdoptionPolicy, "adopt", ackv1alpha1.AnnotationAdoptionFields, `{"arn":"`+bookARN+`"}`)),
			rm:         &fakeRM{readOne: readOneReturns(), resolveRefs: refErr(errors.New("referenced Shelf not found"))},
			wantResult: resynced,
			wantAWS:    []string{"ReadOne"},
		},
		{
			name:       "a read-only resource is read even when its references cannot be resolved",
			cr:         newBook(withARN(bookARN), withAnnotations(ackv1alpha1.AnnotationReadOnly, "true")),
			rm:         &fakeRM{readOne: readOneReturns(), resolveRefs: refErr(errors.New("referenced Shelf not found"))},
			wantResult: resynced,
			wantAWS:    []string{"ReadOne"},
		},
		{
			name:           "a failure to ensure tags stops the reconcile",
			cr:             newBook(managed(), withARN(bookARN), wasSynced()),
			rm:             &fakeRM{ensureTags: func(acktypes.AWSResource) error { return errors.New("tags") }},
			wantErr:        "tags",
			wantAWS:        []string{},
			wantConditions: recoverable,
		},
	})
}
