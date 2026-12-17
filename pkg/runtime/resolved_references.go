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
	"fmt"
	"reflect"

	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// The fields a reference fills, such as a Nodegroup's clusterName from its
// clusterRef, are not kept in the CR: the spec patches clear them again
// (patchResourceMetadataAndSpec). The delete path needs them as well, since
// ReadOne and Delete may not find the resource without them, and resolving
// the references again fails when the referenced CR is gone, not synced or
// terminal. So Sync keeps the values of the last successful resolution in
// the AnnotationResolvedReferences annotation, and the delete path uses them
// when it cannot resolve the references.

// resolvedReferenceValues returns the spec fields that resolving the
// references filled in resolved, as a JSON merge patch of the spec: the
// fields that ClearResolvedReferences clears. It returns "" when there are
// none.
func resolvedReferenceValues(
	rm acktypes.AWSResourceManager,
	resolved acktypes.AWSResource,
) (string, error) {
	full, err := resourceSpec(resolved)
	if err != nil {
		return "", err
	}
	cleared, err := resourceSpec(rm.ClearResolvedReferences(resolved))
	if err != nil {
		return "", err
	}
	diff := specDiff(full, cleared)
	if len(diff) == 0 {
		return "", nil
	}
	b, err := json.Marshal(diff)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// saveResolvedReferences records in desired's AnnotationResolvedReferences
// annotation the fields that resolving the references filled in resolved,
// and removes the annotation when the resource has no references. It patches
// the CR only when the value changes, and sets the annotation on resolved as
// well, so that a later metadata patch from desired to an object derived
// from resolved does not see a difference.
func (r *resourceReconciler) saveResolvedReferences(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	resolved acktypes.AWSResource,
	hasReferences bool,
) error {
	value := ""
	if hasReferences {
		v, err := resolvedReferenceValues(rm, resolved)
		if err != nil {
			return err
		}
		value = v
	}
	if value == desired.MetaObject().GetAnnotations()[ackv1alpha1.AnnotationResolvedReferences] {
		return nil
	}
	rlog := ackrtlog.FromContext(ctx)
	orig := desired.DeepCopy()
	for _, res := range []acktypes.AWSResource{desired, resolved} {
		setResolvedReferencesAnnotation(res, value)
	}
	patched := desired.DeepCopy()
	err := patchMetadataAndSpec(ctx, r.kc, patched.RuntimeObject(), client.MergeFrom(orig.RuntimeObject()))
	rlog.Debug("saved resolved references", "value", value, "error", err)
	return err
}

func setResolvedReferencesAnnotation(res acktypes.AWSResource, value string) {
	meta := res.MetaObject()
	a := meta.GetAnnotations()
	if value == "" {
		if _, ok := a[ackv1alpha1.AnnotationResolvedReferences]; !ok {
			return
		}
		delete(a, ackv1alpha1.AnnotationResolvedReferences)
	} else {
		if a == nil {
			a = map[string]string{}
		}
		a[ackv1alpha1.AnnotationResolvedReferences] = value
	}
	meta.SetAnnotations(a)
}

// withSavedReferences returns a copy of res whose spec has the values from
// its AnnotationResolvedReferences annotation merged in. It returns false
// when res has no such annotation.
func (r *resourceReconciler) withSavedReferences(
	res acktypes.AWSResource,
) (acktypes.AWSResource, bool, error) {
	saved := res.MetaObject().GetAnnotations()[ackv1alpha1.AnnotationResolvedReferences]
	if saved == "" {
		return res, false, nil
	}
	var values map[string]interface{}
	if err := json.Unmarshal([]byte(saved), &values); err != nil {
		return res, false, fmt.Errorf("annotation %s: %w", ackv1alpha1.AnnotationResolvedReferences, err)
	}
	u, err := k8sruntime.DefaultUnstructuredConverter.ToUnstructured(res.DeepCopy().RuntimeObject())
	if err != nil {
		return res, false, err
	}
	spec, _ := u["spec"].(map[string]interface{})
	u["spec"] = mergeSpec(spec, values)
	obj := r.rd.EmptyRuntimeObject()
	if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(u, obj); err != nil {
		return res, false, err
	}
	return r.rd.ResourceFromRuntimeObject(obj), true, nil
}

func resourceSpec(res acktypes.AWSResource) (map[string]interface{}, error) {
	u, err := k8sruntime.DefaultUnstructuredConverter.ToUnstructured(res.RuntimeObject())
	if err != nil {
		return nil, err
	}
	spec, _ := u["spec"].(map[string]interface{})
	return spec, nil
}

// specDiff returns the fields of a that b does not have or has with another
// value, descending into objects. A list that differs is returned whole.
func specDiff(a, b map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			out[k] = av
			continue
		}
		am, aIsMap := av.(map[string]interface{})
		bm, bIsMap := bv.(map[string]interface{})
		if aIsMap && bIsMap {
			if d := specDiff(am, bm); len(d) > 0 {
				out[k] = d
			}
			continue
		}
		if !reflect.DeepEqual(av, bv) {
			out[k] = av
		}
	}
	return out
}

// mergeSpec merges values into spec the way a JSON merge patch does, except
// that it never removes a field.
func mergeSpec(spec, values map[string]interface{}) map[string]interface{} {
	if spec == nil {
		spec = map[string]interface{}{}
	}
	for k, v := range values {
		vm, vIsMap := v.(map[string]interface{})
		sm, sIsMap := spec[k].(map[string]interface{})
		if vIsMap && sIsMap {
			spec[k] = mergeSpec(sm, vm)
			continue
		}
		spec[k] = v
	}
	return spec
}
