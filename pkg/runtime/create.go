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
	"net/http"
	"time"

	backoff "github.com/cenkalti/backoff/v4"
	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// statusAfterCreateBackoff spaces the attempts of patchStatusAfterCreate, and
// statusAfterCreateTimeout limits the whole of it: the attempts, the one in
// flight included, the waits between them and the read of the CR after a
// failure. Its clock starts when the patch starts, not when the controller
// starts shutting down, since the patch is not canceled with the reconcile's
// context.
var (
	statusAfterCreateBackoff = wait.Backoff{
		Steps:    5,
		Duration: 200 * time.Millisecond,
		Factor:   2,
		Jitter:   0.1,
	}
	statusAfterCreateTimeout = shutdownGracePeriod
)

// createResource marks the CR as managed by ACK, calls one or more AWS APIs to
// create the backend AWS resource and patches the CR's Metadata, Spec and
// Status back to the Kubernetes API.
//
// When the backend resource modification fails, we return an error along with
// the latest observed state of the CR, and the HandleReconcileError wrapper
// ensures that the CR's Status is patched back to the Kubernetes API. This is
// done in order to ensure things like Conditions are appropriately saved on
// the resource.
//
// The function returns a copy of the CR that has most recently been patched
// back to the Kubernetes API.
//
// stored is the CR with the status the API server holds, the base of the
// status patch at the end of the reconcile (Sync's desired). Once the status
// is patched right after Create, stored's status is moved forward to match;
// see patchStatusAfterCreate.
func (r *resourceReconciler) createResource(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
	stored acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.createResource")
	defer func() {
		exit(err)
	}()

	var latest acktypes.AWSResource // the newly created resource

	// Before we create the backend AWS service resources, let's first mark
	// the CR as being managed by ACK. Internally, this means adding a
	// finalizer to the CR; a finalizer that is removed once ACK no longer
	// manages the resource OR if the backend AWS service resource is
	// properly deleted.
	if !r.rd.IsManaged(desired) {
		if err = r.setResourceManaged(ctx, rm, desired); err != nil {
			return nil, err
		}

		// Ensure tags again after adding the finalizer and patching the
		// resource. Patching desired resource omits the controller tags
		// because they are not persisted in etcd. So we again ensure
		// that tags are present before performing the create operation.
		rlog.Enter("rm.EnsureTags")
		err = rm.EnsureTags(ctx, desired, r.sc.GetMetadata())
		rlog.Exit("rm.EnsureTags", err)
		if err != nil {
			return desired, err
		}
	}

	// Hand Create a copy, never `desired` itself, so that `desired` remains a
	// record of what the user declared. Generated sdkCreate only deep-copies the
	// resource it is given partway through: a `custom_implementation` returns
	// before that point and a sdk_create_pre_build_request hook runs before it, so
	// either can mutate the object it receives. This mirrors updateResource, which
	// hands Update `reconcileDesired` for the same reason.
	//
	// Taken after the block above, so the copy carries the finalizer and the
	// controller tags that setResourceManaged and EnsureTags just applied.
	reconcileDesired := desired.DeepCopy()

	rlog.Enter("rm.Create")
	latest, err = rm.Create(ctx, reconcileDesired)
	rlog.Exit("rm.Create", err)

	// `desired`, not `reconcileDesired`; before the error check. See ensureReferences.
	latest = r.ensureReferences(ctx, rm, desired, latest)

	// Set when the resource was created but a later call in the same Create
	// failed. The post-create steps below still run, and this error is
	// returned once they have.
	var postCreateErr error

	if err != nil && ackerr.IsPostCreateError(err) {
		// The resource exists in AWS, so keep the finalizer. Unmanaging here
		// would orphan it: the next reconciliation finds an existing resource
		// with no finalizer and terminally conditions it as not managed by ACK.
		//
		// Finish the post-create steps rather than returning: HandleReconcileError
		// patches only the status, so returning now would drop whatever the
		// Create response set in the spec and metadata, such as AWS-assigned
		// defaults.
		//
		// Must precede the AWS error check below, which a PostCreateError also
		// satisfies.
		postCreateErr = err
		err = nil
	}

	if err != nil {
		// Here we're deciding to set a resource as unmanaged
		// if the error is an AWS API Error. This will ensure
		// that we're only managing (put finalizer) the resources
		// that actually exist in AWS.
		if _, ok := ackerr.AWSError(err); ok {
			mErr := r.setResourceUnmanaged(ctx, rm, desired)
			if mErr != nil {
				return latest, err
			}
		}
		return latest, err
	}

	// The resource now exists in AWS. Record what Create returned, its
	// identifiers above all, before anything else can fail or stop the
	// controller.
	r.patchStatusAfterCreate(ctx, stored, latest)

	rlog.Enter("rm.ReadOne")
	observed, err := rm.ReadOne(ctx, latest)
	rlog.Exit("rm.ReadOne", err)
	if err != nil {
		if err == ackerr.NotFound {
			// Some eventually-consistent APIs return a 404 from a
			// ReadOne operation immediately after a successful
			// Create operation. In these exceptional cases
			// we retry the ReadOne operation with a backoff
			// until we get the expected 200 from the ReadOne.
			rlog.Enter("rm.delayedReadOneAfterCreate")
			observed, err = r.delayedReadOneAfterCreate(ctx, rm, latest)
			rlog.Exit("rm.delayedReadOneAfterCreate", err)
			if err != nil {
				return latest, err
			}
		} else {
			return latest, err
		}
	}

	// Take the status from the latest ReadOne
	latest.SetStatus(observed)

	// Ensure that we are patching any changes to the annotations/metadata and
	// the Spec that may have been set by the resource manager's successful
	// Create call above.
	latest, err = r.patchResourceMetadataAndSpec(ctx, rm, desired, latest)
	if err != nil {
		return latest, err
	}
	if postCreateErr != nil {
		// Requeue so the update path retries what failed after the create.
		err = postCreateErr
		return latest, err
	}
	rlog.Info("created new resource")

	return latest, nil
}

// patchStatusAfterCreate patches the status of the CR with that of latest, the
// resource that Create returned, and retries on errors that may pass.
//
// Otherwise the status of a new resource reaches the CR only at the end of the
// reconcile: after ReadOne, which retries for up to backoffReadOneTimeout on
// eventually consistent APIs, and after the metadata and spec patch. A
// controller that stopped before then, killed, out of memory or on a node that
// was lost, left a resource in AWS whose identifier the CR did not have, and
// the next reconcile created it again.
//
// stored is the CR with the status the API server holds. The conditions are
// left out: they are those of the previous reconcile until the end of this
// one. Once the patch succeeds, stored's status is set to what it wrote, so
// that the status patch at the end of the reconcile, which is computed from
// stored, also writes back any field that ReadOne returns to its earlier value,
// such as a state that Create reported as pending.
//
// A failure is only logged: the status patch at the end of the reconcile tries
// again. When the failure does not show that the API server rejected the
// patch, such as a timeout or a dropped connection, the patch may have been
// applied all the same, and stored's status is read again from the API server;
// failing that, or when statusAfterCreateTimeout has run out, it is emptied, so
// that the status patch at the end of the reconcile writes every field that is
// set.
func (r *resourceReconciler) patchStatusAfterCreate(
	ctx context.Context,
	stored acktypes.AWSResource,
	latest acktypes.AWSResource,
) {
	rlog := ackrtlog.FromContext(ctx)
	written := stored.DeepCopy()
	setStatusWithoutConditions(written, latest)

	// Not canceled with ctx: a shutdown is when this patch matters most.
	// statusAfterCreateTimeout limits it instead.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusAfterCreateTimeout)
	defer cancel()
	// Any attempt counts, not only the last: an earlier one may have been
	// applied before a later one was rejected.
	maybeApplied := false
	var lastErr error
	// Unlike retry.OnError, the waits between attempts end with ctx too.
	err := wait.ExponentialBackoffWithContext(ctx, statusAfterCreateBackoff,
		func(ctx context.Context) (bool, error) {
			// Not through patchResourceStatus: patchObject drops the
			// deadline of ctx, and retry.RetryOnConflict returns nil for an
			// error that wraps a context error, so a patch cut at the
			// deadline would look applied.
			err := r.kc.Status().Patch(ctx,
				written.DeepCopy().RuntimeObject(),
				client.MergeFrom(stored.DeepCopy().RuntimeObject()),
			)
			if apierrors.IsNotFound(err) {
				// The CR is gone: there is nothing to patch.
				return true, nil
			}
			if err != nil && !isRejectedPatch(err) {
				maybeApplied = true
			}
			if err != nil && isTransientAPIError(err) {
				lastErr = err
				return false, nil
			}
			return err == nil, err
		},
	)
	if wait.Interrupted(err) && lastErr != nil {
		err = lastErr
	}
	if err == nil {
		setStatusWithoutConditions(stored, written)
		return
	}
	rlog.Info(
		"unable to patch the status right after create, the end of the reconcile tries again",
		"error", err.Error(),
	)
	if !maybeApplied {
		return
	}
	current, err := r.getAWSResource(ctx, ctrlrt.Request{
		NamespacedName: types.NamespacedName{
			Namespace: stored.MetaObject().GetNamespace(),
			Name:      stored.MetaObject().GetName(),
		},
	})
	if err != nil {
		rlog.Info(
			"unable to read the status after a failed patch, the end of the reconcile writes all of it",
			"error", err.Error(),
		)
		current = r.rd.ResourceFromRuntimeObject(r.rd.EmptyRuntimeObject())
	}
	setStatusWithoutConditions(stored, current)
}

// isRejectedPatch returns true if err shows that the API server did not apply
// the patch: a 4xx status other than 408 and 429.
func isRejectedPatch(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= 400 && code < 500 &&
		code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// isTransientAPIError returns true if err, returned by the Kubernetes API
// server or on the way to it, may pass when the request is sent again.
func isTransientAPIError(err error) bool {
	return apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsInternalError(err) ||
		utilnet.IsConnectionRefused(err) ||
		utilnet.IsConnectionReset(err) ||
		utilnet.IsHTTP2ConnectionLost(err) ||
		utilnet.IsProbableEOF(err) ||
		utilnet.IsTimeout(err)
}

// delayedReadOneAfterCreate is a helper function called when a ReadOne call
// fails with a 404 error right after a Create call. It uses a backoff/retry
// mechanism to retrieve the observed state right after a readone call.
func (r *resourceReconciler) delayedReadOneAfterCreate(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	res acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("r.delayedReadOneAfterCreate")
	defer func() {
		exit(err)
	}()

	bo := backoff.NewExponentialBackOff()
	bo.MaxElapsedTime = backoffReadOneTimeout
	// Stop at once when ctx is canceled, for example when the shutdown grace
	// period has passed, so the created resource is still patched to the
	// status before the controller Pod is killed.
	ticker := backoff.NewTicker(backoff.WithContext(bo, ctx))
	attempts := 0

	var observed acktypes.AWSResource

	for range ticker.C {
		attempts++

		rlog.Enter(fmt.Sprintf("rm.ReadOne (attempt %d)", attempts))
		observed, err = rm.ReadOne(ctx, res)
		rlog.Exit(fmt.Sprintf("rm.ReadOne (attempt %d)", attempts), err)
		if err == nil || err != ackerr.NotFound {
			ticker.Stop()
			break
		}
	}
	if err != nil {
		return res, ackerr.NewReadOneFailAfterCreate(attempts)
	}
	return observed, nil
}
