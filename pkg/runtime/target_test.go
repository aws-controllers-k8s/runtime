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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	ctrlrt "sigs.k8s.io/controller-runtime"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
)

// The status patch for a drift replaces the conditions the resource had with
// the three that report the drift, and changes nothing else.
func TestFailBeforeSync_PatchesOnlyTheConditions(t *testing.T) {
	cr := newBook(managed(), withARN("arn:aws:iam::111111111111:policy/mybook"), withConditions(
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeResourceSynced, Status: corev1.ConditionTrue},
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeReady, Status: corev1.ConditionTrue},
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeReferencesResolved, Status: corev1.ConditionTrue},
		&ackv1alpha1.Condition{Type: ackv1alpha1.ConditionTypeLateInitialized, Status: corev1.ConditionTrue},
	))
	cr.obj.SetGeneration(3)
	env := newEnv(t, withCR(cr))

	result, err := env.r.failBeforeSync(context.Background(), env.stored(), nil, errors.New("drifted"))

	require.EqualError(t, err, "drifted")
	assert.Equal(t, ctrlrt.Result{}, result)
	assert.Equal(t, []string{"status"}, env.writes)
	require.Len(t, env.statusPatches[0], 1, "the patch changes only the conditions: %v", env.statusPatches[0])
	got := map[string]string{}
	for _, c := range env.stored().Conditions() {
		reason := "<nil>"
		if c.Reason != nil {
			reason = *c.Reason
		}
		got[string(c.Type)] = fmt.Sprintf("%s %s %s %d", c.Status, reason, *c.Message, c.ObservedGeneration)
	}
	assert.Equal(t, map[string]string{
		"ACK.Recoverable":    "True <nil> drifted 3",
		"ACK.ResourceSynced": "Unknown drifted " + ackcondition.UnknownSyncedMessage + " 3",
		"Ready":              "False ACK.Recoverable drifted 3",
	}, got)
}
