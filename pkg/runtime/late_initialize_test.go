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

	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

func TestReconcile_LateInitialize(t *testing.T) {
	runReconcileCases(t, []reconcileCase{
		{
			name: "late-initialized fields are persisted",
			cr:   newBook(managed(), withARN(bookARN)),
			rm: &fakeRM{readOne: readOneReturns(), lateInit: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				li := res.DeepCopy().(*fakeResource)
				li.setSpec("edition", "1")
				return li, nil
			}},
			wantResult: resynced,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, "1", env.stored().spec("edition"))
			},
		},
		{
			name: "a late initialization in progress is persisted and requeued",
			cr:   newBook(managed(), withARN(bookARN)),
			rm: &fakeRM{readOne: readOneReturns(), lateInit: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				li := res.DeepCopy().(*fakeResource)
				li.setSpec("edition", "1")
				return li, requeue.NeededAfter(errors.New("not yet"), 5*time.Second)
			}},
			wantResult:     ctrlrt.Result{RequeueAfter: 5 * time.Second},
			wantConditions: syncedUnknown,
			check: func(t *testing.T, env *testEnv) {
				assert.Equal(t, "1", env.stored().spec("edition"))
			},
		},
		{
			name: "a failed late initialization is reported",
			cr:   newBook(managed(), withARN(bookARN)),
			rm: &fakeRM{readOne: readOneReturns(), lateInit: func(context.Context, acktypes.AWSResource) (acktypes.AWSResource, error) {
				return nil, errors.New("late init")
			}},
			wantErr: "late init",
		},
		{
			name: "persisting late-initialized fields fails",
			cr:   newBook(managed(), withARN(bookARN)),
			rm: &fakeRM{readOne: readOneReturns(), lateInit: func(_ context.Context, res acktypes.AWSResource) (acktypes.AWSResource, error) {
				li := res.DeepCopy().(*fakeResource)
				li.setSpec("edition", "1")
				return li, nil
			}},
			opts:    []envOption{onSpecPatch(func(func() error) error { return errors.New("etcd unavailable") })},
			wantErr: "etcd unavailable",
		},
	})
}
