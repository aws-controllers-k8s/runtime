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
	"fmt"

	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// Handles the population of ACK Resource fields from annotation.
func (r *resourceReconciler) handlePopulation(
	ctx context.Context,
	desired acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.handlePopulation")
	defer func() {
		exit(err)
	}()
	// If the resource is being adopted by force, we need to access
	// the required field passed by annotation and attempt a read.
	rlog.Debug("Populating Resource")
	adoptionPolicy, err := GetAdoptionPolicy(desired)
	if err != nil {
		return nil, err
	}
	adoptionFields, err := ExtractAdoptionFields(desired)
	if err != nil {
		// if the user does not provide adoption fields and the policy
		// is adopt-or-create, we will assume the adoption fields are passed
		// in Spec
		if adoptionPolicy == AdoptionPolicy_AdoptOrCreate {
			return desired, nil
		}
		return desired, ackerr.NewTerminalError(err)
	}

	populated := desired.DeepCopy()
	err = populated.PopulateResourceFromAnnotation(adoptionFields)
	// maybe don't return errors when it's adopt-or-create?
	//
	// TODO (michaelhtm) change PopulateResourceFromAnnotation to understand
	// adopt-or-create, and validate Spec fields are not nil...
	if err != nil && adoptionPolicy != AdoptionPolicy_AdoptOrCreate {
		return nil, fmt.Errorf("Error populating adoption fields: %v", err)
	}

	return populated, nil
}

// setResourceManagedAndAdopted marks the underlying CR in the supplied AWSResource with
// a finalizer and adopted annotation that indicates the object is under ACK management and will not
// be deleted until that finalizer is removed (in setResourceUnmanaged())
//
// The observed Status (from ReadOne) is persisted BEFORE the finalizer and
// adopted annotation. Metadata and status are separate subresources, so the
// two writes cannot be atomic; ordering status first means a failure or
// crash between them leaves the resource unadopted, and the next reconcile
// re-enters the adoption path and retries. The reverse order can persist
// adopted=true with an empty Status, after which NeedAdoption is false and
// the discovered Status is never recovered.
func (r *resourceReconciler) setResourceManagedAndAdopted(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	res acktypes.AWSResource,
) error {
	if r.rd.IsManaged(res) {
		return nil
	}
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.setResourceManagedAndAdopted")
	defer func() {
		exit(err)
	}()

	if err = r.patchResourceStatus(ctx, desired, res); err != nil {
		return err
	}

	orig := res.DeepCopy().RuntimeObject()
	r.rd.MarkManaged(res)
	r.rd.MarkAdopted(res)
	res, err = r.patchResourceMetadataAndSpec(ctx, rm, r.rd.ResourceFromRuntimeObject(orig), res)
	if err != nil {
		return err
	}
	rlog.Debug("marked resource as managed and adopted")
	return nil
}
