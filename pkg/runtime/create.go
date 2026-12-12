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

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go"
	backoff "github.com/cenkalti/backoff/v4"
	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	"github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
)

// backoffReadOneTimeout limits delayedReadOneAfterCreate.
const backoffReadOneTimeout = 10 * time.Second

// statusAfterCreateBackoff spaces the attempts of patchStatusAfterCreate, and
// statusAfterCreateTimeout limits all of it. Its clock starts with the patch,
// not with the shutdown, since the patch is not canceled with the reconcile.
var (
	statusAfterCreateBackoff = wait.Backoff{
		Steps:    5,
		Duration: 200 * time.Millisecond,
		Factor:   2,
		Jitter:   0.1,
	}
	statusAfterCreateTimeout = shutdownGracePeriod
)

// createResource creates the AWS resource and patches the CR.
//
// stored is the CR with the status the API server holds, the base of the
// status patch at the end of the reconcile. patchStatusAfterCreate moves its
// status forward once the status is patched right after Create.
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

	// The finalizer goes on before Create so a created resource is never orphaned.
	if !r.rd.IsManaged(desired) {
		if err = r.setResourceManaged(ctx, rm, desired); err != nil {
			return nil, err
		}

		// The patch dropped the controller tags, which are not stored; add them again.
		rlog.Enter("rm.EnsureTags")
		err = rm.EnsureTags(ctx, desired, r.sc.GetMetadata())
		rlog.Exit("rm.EnsureTags", err)
		if err != nil {
			return ackcondition.WithRecoverableCondition(desired, err), err
		}
	}

	latest, postCreateErr, err := r.callCreate(ctx, rm, desired)
	if err != nil {
		return latest, err
	}

	// Store the identifiers before anything else can fail or stop the controller.
	r.patchStatusAfterCreate(ctx, stored, latest)

	observed, err := r.readOneAfterCreate(ctx, rm, latest)
	if err != nil {
		return latest, err
	}

	latest.SetStatus(observed)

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

// callCreate calls Create with a copy of desired; postCreateErr means the resource exists but a later step failed.
func (r *resourceReconciler) callCreate(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	desired acktypes.AWSResource,
) (latest acktypes.AWSResource, postCreateErr error, err error) {
	rlog := ackrtlog.FromContext(ctx)

	// Hand Create a copy so desired stays what the user declared: a
	// custom_implementation or sdk_create_pre_build_request hook can mutate its
	// input before generated code copies it. Taken after createResource marked
	// desired managed, so the copy carries the finalizer and controller tags.
	reconcileDesired := desired.DeepCopy()

	rlog.Enter("rm.Create")
	latest, err = rm.Create(ctx, reconcileDesired)
	rlog.Exit("rm.Create", err)
	latest, err = checkReturned("Create", latest, reconcileDesired, err)

	// `desired`, not `reconcileDesired`; before the error check. See ensureReferences.
	latest = r.ensureReferences(ctx, rm, desired, latest)

	if err != nil && ackerr.IsPostCreateError(err) {
		// The resource exists in AWS, so keep the finalizer; unmanaging would
		// orphan it. Finish the post-create patches rather than returning:
		// HandleReconcileError patches only the status and would drop what
		// Create set in the spec, such as AWS-assigned defaults. Checked before
		// the AWS error below, which a PostCreateError also satisfies.
		return latest, err, nil
	}

	if err != nil {
		// Release the CR only when AWS rejected the create.
		if createRejected(err) {
			// A failure to unmanage is dropped: err is the one to report.
			_ = r.setResourceUnmanaged(ctx, rm, desired)
		}
		return latest, nil, err
	}
	return latest, nil, nil
}

// readOneAfterCreate reads the new resource, retrying a NotFound from an eventually consistent API.
func (r *resourceReconciler) readOneAfterCreate(
	ctx context.Context,
	rm acktypes.AWSResourceManager,
	latest acktypes.AWSResource,
) (acktypes.AWSResource, error) {
	rlog := ackrtlog.FromContext(ctx)
	rlog.Enter("rm.ReadOne")
	observed, err := rm.ReadOne(ctx, latest)
	rlog.Exit("rm.ReadOne", err)
	observed, err = checkReturned("ReadOne", observed, latest, err)
	if err != ackerr.NotFound {
		return observed, err
	}
	rlog.Enter("rm.delayedReadOneAfterCreate")
	observed, err = r.delayedReadOneAfterCreate(ctx, rm, latest)
	rlog.Exit("rm.delayedReadOneAfterCreate", err)
	return observed, err
}

// patchStatusAfterCreate patches the CR's status with what Create returned,
// retrying errors that may pass.
//
// Otherwise the new status reaches the CR only at the end of the reconcile,
// after ReadOne's retries and the spec patch. A controller that stopped before
// then left a resource in AWS whose identifier the CR did not have, and the
// next reconcile created it again.
//
// Conditions are left out; they are rebuilt at the end of the reconcile. On
// success stored's status becomes what was written, so the final patch also
// writes back fields that ReadOne returns to an earlier value. A failure is
// only logged. If it may still have applied, such as a timeout, stored's
// status is read again, or emptied so the final patch writes every field.
func (r *resourceReconciler) patchStatusAfterCreate(
	ctx context.Context,
	stored acktypes.AWSResource,
	latest acktypes.AWSResource,
) {
	rlog := ackrtlog.FromContext(ctx)
	written := stored.DeepCopy()
	setStatusWithoutConditions(written, latest)

	// Not canceled with ctx: a shutdown is when this patch matters most.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusAfterCreateTimeout)
	defer cancel()
	// An earlier attempt may have applied even if a later one was rejected.
	maybeApplied := false
	var lastErr error
	// Unlike retry.OnError, the waits between attempts end with ctx too.
	err := wait.ExponentialBackoffWithContext(ctx, statusAfterCreateBackoff,
		func(ctx context.Context) (bool, error) {
			// Not through patchResourceStatus: patchObject drops ctx's
			// deadline, and RetryOnConflict returns nil for a wrapped context
			// error, so a patch cut at the deadline would look applied.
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

// delayedReadOneAfterCreate retries ReadOne with a backoff until it finds the resource.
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
	// Stop when ctx is canceled so the status is still patched before shutdown.
	ticker := backoff.NewTicker(backoff.WithContext(bo, ctx))
	attempts := 0

	var observed acktypes.AWSResource

	for range ticker.C {
		attempts++

		rlog.Enter(fmt.Sprintf("rm.ReadOne (attempt %d)", attempts))
		observed, err = rm.ReadOne(ctx, res)
		rlog.Exit(fmt.Sprintf("rm.ReadOne (attempt %d)", attempts), err)
		if err != ackerr.NotFound {
			ticker.Stop()
			break
		}
	}
	if err == ackerr.NotFound {
		return res, ackerr.NewReadOneFailAfterCreate(attempts)
	}
	if err != nil {
		return res, fmt.Errorf("%w: %w", ackerr.NewReadOneFailAfterCreate(attempts), err)
	}
	return checkReturned("ReadOne", observed, res, nil)
}

// isRejectedPatch reports a 4xx other than 408 and 429.
func isRejectedPatch(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= 400 && code < 500 &&
		code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// isTransientAPIError reports an API server error that may pass on retry.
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

// createRejected reports an AWS error that means the resource was not
// created. A server fault, a throttle, a timeout or a requeue may hide a
// create that went through, so the finalizer stays to keep it managed.
func createRejected(err error) bool {
	var requeueAfter *requeue.RequeueNeededAfter
	var requeueNow *requeue.RequeueNeeded
	if errors.As(err, &requeueAfter) || errors.As(err, &requeueNow) {
		return false
	}
	awsErr, ok := ackerr.AWSError(err)
	if !ok || awsErr.ErrorFault() == smithy.FaultServer {
		return false
	}
	code := awsErr.ErrorCode()
	if _, throttle := retry.DefaultThrottleErrorCodes[code]; throttle {
		return false
	}
	if _, retryable := retry.DefaultRetryableErrorCodes[code]; retryable {
		return false
	}
	var withStatus interface{ HTTPStatusCode() int }
	if errors.As(err, &withStatus) {
		status := withStatus.HTTPStatusCode()
		return status < http.StatusInternalServerError && status != http.StatusTooManyRequests
	}
	return true
}
