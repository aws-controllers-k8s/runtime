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
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8srtschema "k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackmocks "github.com/aws-controllers-k8s/runtime/mocks/pkg/types"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// A Nodegroup-like spec: clusterName comes from clusterRef, and
// vpc.subnetIDs from vpc.subnetRefs.
func refSpec(resolved bool) map[string]interface{} {
	vpc := map[string]interface{}{
		"subnetRefs": []interface{}{map[string]interface{}{"from": map[string]interface{}{"name": "s1"}}},
		"public":     true,
	}
	spec := map[string]interface{}{
		"name":       "ng",
		"clusterRef": map[string]interface{}{"from": map[string]interface{}{"name": "c1"}},
		"vpc":        vpc,
	}
	if resolved {
		spec["clusterName"] = "c1"
		vpc["subnetIDs"] = []interface{}{"subnet-1"}
	}
	return spec
}

const savedRefs = `{"clusterName":"c1","vpc":{"subnetIDs":["subnet-1"]}}`

// clearRefs mimics a generated ClearResolvedReferences for refSpec.
func clearRefs(res acktypes.AWSResource) acktypes.AWSResource {
	c := res.DeepCopy().(*uResource)
	unstructured.RemoveNestedField(c.obj.Object, "spec", "clusterName")
	unstructured.RemoveNestedField(c.obj.Object, "spec", "vpc", "subnetIDs")
	return c
}

// named gives the fake a metadata map, which MetaObject shares with it, as a
// generated resource's MetaObject shares its ObjectMeta.
func named(u *uResource) *uResource {
	u.obj.SetName("ng")
	return u
}

func refsManager() *ackmocks.AWSResourceManager {
	rm := &ackmocks.AWSResourceManager{}
	rm.On("ClearResolvedReferences", mock.Anything).Return(clearRefs)
	return rm
}

func TestResolvedReferenceValues(t *testing.T) {
	require := require.New(t)
	rm := refsManager()

	got, err := resolvedReferenceValues(rm, newUResource(nil, refSpec(true)))
	require.NoError(err)
	require.JSONEq(savedRefs, got)

	got, err = resolvedReferenceValues(rm, newUResource(nil, refSpec(false)))
	require.NoError(err)
	require.Equal("", got)
}

func TestSaveResolvedReferences(t *testing.T) {
	require := require.New(t)
	rd := &ackmocks.AWSResourceDescriptor{}
	rec, kc := newPreDeleteReconciler(rd)
	var patches []string
	kc.On("Patch", mock.Anything, mock.Anything, mock.Anything).Return(nil).Run(func(args mock.Arguments) {
		data, err := args.Get(2).(client.Patch).Data(args.Get(1).(client.Object))
		require.NoError(err)
		patches = append(patches, string(data))
	})
	rm := refsManager()
	ctx := context.Background()

	desired := named(newUResource(nil, refSpec(false)))
	resolved := named(newUResource(nil, refSpec(true)))
	require.NoError(rec.saveResolvedReferences(ctx, rm, desired, resolved, true))
	require.Len(patches, 1)
	var patch map[string]interface{}
	require.NoError(json.Unmarshal([]byte(patches[0]), &patch))
	require.Equal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": map[string]interface{}{
		ackv1alpha1.AnnotationResolvedReferences: savedRefs,
	}}}, patch, "only the annotation is patched")
	for _, res := range []*uResource{desired, resolved} {
		require.Equal(savedRefs, res.obj.GetAnnotations()[ackv1alpha1.AnnotationResolvedReferences])
	}

	// The same values again: no patch.
	require.NoError(rec.saveResolvedReferences(ctx, rm, desired, named(newUResource(nil, refSpec(true))), true))
	require.Len(patches, 1)

	// The references are gone from the spec: the annotation is removed.
	require.NoError(rec.saveResolvedReferences(ctx, rm, desired, desired.DeepCopy(), false))
	require.Len(patches, 2)
	require.NotContains(desired.obj.GetAnnotations(), ackv1alpha1.AnnotationResolvedReferences)
}

type deletingUResource struct{ *uResource }

func (r *deletingUResource) IsBeingDeleted() bool { return true }

// TestDelete_SavedReferences verifies that when the references of a CR being
// deleted do not resolve, ReadOne gets the values the last Sync saved,
// whether the referenced CR is not synced or gone.
func TestDelete_SavedReferences(t *testing.T) {
	gone := apierrors.NewNotFound(
		k8srtschema.GroupResource{Group: "eks.services.k8s.aws", Resource: "clusters"}, "c1")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"referenced CR not synced", ackerr.ResourceReferenceNotSyncedFor("Cluster", "default", "c1")},
		{"referenced CR terminal", ackerr.ResourceReferenceTerminalFor("Cluster", "default", "c1")},
		{"referenced CR gone", gone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			rd := &ackmocks.AWSResourceDescriptor{}
			rd.On("GroupVersionKind").Return(k8srtschema.GroupVersionKind{
				Group: "bookstore.services.k8s.aws", Kind: "Book",
			})
			rd.On("IsManaged", mock.Anything).Return(true)
			rd.On("EmptyRuntimeObject").Return(func() client.Object { return &unstructured.Unstructured{} })
			rd.On("ResourceFromRuntimeObject", mock.Anything).Return(func(o client.Object) acktypes.AWSResource {
				return &uResource{obj: o.(*unstructured.Unstructured)}
			})
			rec, _ := newPreDeleteReconciler(rd)

			res := &deletingUResource{newUResource(map[string]string{
				ackv1alpha1.AnnotationDeletionPolicy:     string(ackv1alpha1.DeletionPolicyDelete),
				ackv1alpha1.AnnotationResolvedReferences: savedRefs,
			}, refSpec(false))}

			// Stop at ReadOne: it is called with the saved values. Without
			// them it returns NotFound, as a generated ReadOne does when a
			// required field is unset, and the finalizer would be removed.
			found := errors.New("ReadOne got the saved values")
			rm := &ackmocks.AWSResourceManager{}
			rm.On("ResolveReferences", mock.Anything, mock.Anything, res).Return(res, true, tc.err)
			rm.On("ReadOne", mock.Anything, mock.MatchedBy(func(r acktypes.AWSResource) bool {
				u, ok := r.(*uResource)
				if !ok {
					return false
				}
				name, _, _ := unstructured.NestedString(u.obj.Object, "spec", "clusterName")
				subnets, _, _ := unstructured.NestedStringSlice(u.obj.Object, "spec", "vpc", "subnetIDs")
				public, _, _ := unstructured.NestedBool(u.obj.Object, "spec", "vpc", "public")
				return name == "c1" && len(subnets) == 1 && subnets[0] == "subnet-1" && public
			})).Return(nil, found)
			rm.On("ReadOne", mock.Anything, mock.Anything).Return(nil, ackerr.NotFound)

			_, err := rec.reconcile(context.Background(), rm, res)
			require.ErrorIs(err, found)
		})
	}
}
