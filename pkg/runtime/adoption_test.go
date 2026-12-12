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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
)

func TestReconcile_Adoption(t *testing.T) {
	adopt := func(policy, fields string) bookOption {
		if fields == "" {
			return withAnnotations(ackv1alpha1.AnnotationAdoptionPolicy, policy)
		}
		return withAnnotations(ackv1alpha1.AnnotationAdoptionPolicy, policy, ackv1alpha1.AnnotationAdoptionFields, fields)
	}
	byARN := `{"arn":"` + bookARN + `"}`
	fromAWS := readOneReturns(withSpec("title", "from AWS"), withStatus("state", "available"))
	terminal := map[string]string{
		string(ackv1alpha1.ConditionTypeTerminal):       "True",
		string(ackv1alpha1.ConditionTypeResourceSynced): "False",
		string(ackv1alpha1.ConditionTypeReady):          "False",
	}

	runReconcileCases(t, []reconcileCase{
		{
			name:           "adopt takes the spec and status from AWS",
			cr:             newBook(adopt("adopt", byARN), withSpec("title", "dune")),
			rm:             &fakeRM{readOne: fromAWS},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne"},
			wantConditions: syncedTrue,
			check: func(t *testing.T, env *testEnv) {
				stored := env.stored()
				assert.Equal(t, []string{bookFinalizer}, stored.obj.GetFinalizers())
				assert.True(t, IsAdopted(stored))
				assert.Equal(t, "from AWS", stored.spec("title"))
				assert.Equal(t, "available", stored.status("state"))
				assert.Equal(t, bookARN, *stored.metadata("arn"))
			},
		},
		{
			name:           "adopt of a resource that is not found is recoverable",
			cr:             newBook(adopt("adopt", byARN)),
			wantResult:     requeuedNotYet,
			wantAWS:        []string{"ReadOne"},
			wantConditions: recoverable,
		},
		{
			name:           "an adopted resource that is gone is recoverable",
			cr:             newBook(managed(), withAnnotations(ackv1alpha1.AnnotationAdopted, "true")),
			wantResult:     requeuedNotYet,
			wantAWS:        []string{"ReadOne"},
			wantConditions: recoverable,
		},
		{
			name:           "an unknown adoption policy is terminal",
			cr:             newBook(adopt("bogus", byARN)),
			wantAWS:        []string{},
			wantConditions: terminal,
			check: func(t *testing.T, env *testEnv) {
				assert.Contains(t, *ackcondition.Terminal(env.stored()).Message, "unrecognized adoption policy bogus")
				assert.Equal(t, 0, env.rm.count("ResolveReferences"))
			},
		},
		{
			name:           "adoption fields that are not JSON are terminal",
			cr:             newBook(adopt("adopt", "not-json")),
			wantAWS:        []string{},
			wantConditions: terminal,
			check: func(t *testing.T, env *testEnv) {
				assert.Contains(t, *ackcondition.Terminal(env.stored()).Message, "failed to parse services.k8s.aws/adoption-fields annotation as JSON")
			},
		},
		{
			name:           "adopt without adoption fields is terminal",
			cr:             newBook(adopt("adopt", "")),
			wantAWS:        []string{},
			wantConditions: terminal,
		},
		{
			name:           "adoption fields that do not populate the resource are terminal",
			cr:             newBook(adopt("adopt", `{"fail":"no such field"}`)),
			wantAWS:        []string{},
			wantConditions: terminal,
			check: func(t *testing.T, env *testEnv) {
				assert.Contains(t, *ackcondition.Terminal(env.stored()).Message, "no such field")
			},
		},
		{
			name:           "the adoption annotations are ignored when the feature is off",
			cr:             newBook(adopt("adopt", byARN)),
			rm:             &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			opts:           []envOption{withoutFeatureGates(featuregate.ResourceAdoption)},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne", "Create", "ReadOne"},
			wantConditions: syncedTrue,
		},
		{
			name:           "adopt-or-create creates a resource that is not found",
			cr:             newBook(adopt("adopt-or-create", byARN), withSpec("title", "dune")),
			rm:             &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			wantResult:     resynced,
			wantAWS:        []string{"ReadOne", "Create", "ReadOne"},
			wantConditions: syncedTrue,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, "dune", env.stored().spec("title"))
			},
		},
		{
			name:       "adopt-or-create without adoption fields identifies the resource by its spec",
			cr:         newBook(adopt("adopt-or-create", ""), withSpec("title", "dune")),
			rm:         &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			wantResult: resynced,
			wantAWS:    []string{"ReadOne", "Create", "ReadOne"},
		},
		{
			name:       "adopt-or-create ignores adoption fields that do not populate the resource",
			cr:         newBook(adopt("adopt-or-create", `{"fail":"no such field"}`)),
			rm:         &fakeRM{readOne: readOneSequence(ackerr.NotFound)},
			wantResult: resynced,
			wantAWS:    []string{"ReadOne", "Create", "ReadOne"},
		},
		{
			name: "adopt-or-create adopts a resource that exists, keeps its spec and requeues",
			cr:   newBook(adopt("adopt-or-create", byARN), withSpec("title", "dune")),
			rm:   &fakeRM{readOne: fromAWS},
			// The update path runs on the next reconcile.
			wantResult:     requeuedNotYet,
			wantAWS:        []string{"ReadOne"},
			wantConditions: syncedUnknown,
			check: func(t *testing.T, env *testEnv) {
				stored := env.stored()
				assert.Equal(t, []string{bookFinalizer}, stored.obj.GetFinalizers())
				assert.True(t, IsAdopted(stored))
				assert.Equal(t, "dune", stored.spec("title"))
				assert.Equal(t, "available", stored.status("state"))
				// The status first: a failure before the adopted annotation
				// leaves the CR to be adopted again, with its status.
				assert.Equal(t, []string{"status", "spec", "status"}, env.writes)
			},
		},
		{
			name: "adopt-or-create leaves the CR unadopted when its status cannot be persisted",
			cr:   newBook(adopt("adopt-or-create", byARN)),
			rm:   &fakeRM{readOne: fromAWS},
			opts: []envOption{onStatusPatch(func(_ context.Context, n int, apply func() error) error {
				if n == 0 {
					return errors.New("etcd unavailable")
				}
				return apply()
			})},
			wantErr: "etcd unavailable",
			wantAWS: []string{"ReadOne"},
			check: func(t *testing.T, env *testEnv) {
				stored := env.stored()
				assert.Empty(t, stored.obj.GetFinalizers())
				assert.False(t, IsAdopted(stored))
				assert.Equal(t, 0, env.countWrites("spec"))
			},
		},
		{
			name:           "a malformed ignore-field-drift annotation is terminal",
			cr:             newBook(managed(), withAnnotations(ackv1alpha1.AnnotationIgnoreFieldDrift, "spec/bad")),
			opts:           []envOption{withFeatureGates(featuregate.IgnoreFieldDrift)},
			wantAWS:        []string{},
			wantConditions: terminal,
			check: func(t *testing.T, env *testEnv) {
				assert.Contains(t, *ackcondition.Terminal(env.stored()).Message, "malformed paths [spec/bad]")
			},
		},
	})
}

func TestAdoptionAnnotations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		annotations []string
		adopted     bool
		need        bool
	}{
		{name: "no annotations"},
		{name: "adopted", annotations: []string{ackv1alpha1.AnnotationAdopted, "true"}, adopted: true},
		{name: "adopted is case-insensitive", annotations: []string{ackv1alpha1.AnnotationAdopted, "TRUE"}, adopted: true},
		{name: "a policy not yet adopted needs adoption", annotations: []string{ackv1alpha1.AnnotationAdoptionPolicy, "adopt", ackv1alpha1.AnnotationAdopted, "false"}, need: true},
		{name: "a policy already adopted does not", annotations: []string{ackv1alpha1.AnnotationAdoptionPolicy, "adopt", ackv1alpha1.AnnotationAdopted, "true"}, adopted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := newBook(withAnnotations(tc.annotations...))
			assert.Equal(t, tc.adopted, IsAdopted(res))
			assert.Equal(t, tc.need, NeedAdoption(res))
		})
	}
}

func TestExtractAdoptionFields(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fields  *string
		want    map[string]string
		wantErr string
	}{
		{name: "fields are parsed", fields: ptr.To(`{"clusterName": "my-cluster", "name": "ng-1234"}`), want: map[string]string{"clusterName": "my-cluster", "name": "ng-1234"}},
		{name: "the annotation is required", wantErr: "services.k8s.aws/adoption-fields annotation is required when adoption-policy is set to 'adopt'"},
		{name: "the annotation must be JSON", fields: ptr.To("not valid json"), wantErr: "failed to parse services.k8s.aws/adoption-fields annotation as JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := newBook()
			if tc.fields != nil {
				res = newBook(withAnnotations(ackv1alpha1.AnnotationAdoptionFields, *tc.fields))
			}
			got, err := ExtractAdoptionFields(res)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
