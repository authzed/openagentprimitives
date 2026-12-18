package agentsession

import (
	"context"
	stderrors "errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// sidecarReconcileFailed decides what a failed sidecar setup step (writing the
// per-session credential Secret, reconciling the separate sidecar pod) does to
// the session.
//
// Once the runner has started, a transient apiserver error is returned so
// controller-runtime retries with backoff: a blip must not end a session that
// is already serving, and the sidecar keeps running on the value it was
// created with in the meantime. Before the runner exists nothing else can
// relay a failure, so the session fails with the cause, as it always has.
//
// Only transient errors are retried. A failure that does not clear by asking
// again — a credential that is missing, expired or revoked, an indeterminate
// use_token check (which fails closed), a pod spec that cannot be built —
// still fails the session whether or not the runner has started.
//
// step names what failed, including the sidecar ref; it prefixes both the
// returned error and the Failed condition message.
func (r *Reconciler) sidecarReconcileFailed(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, ref, step, reason string, err error) (ctrl.Result, error) {
	if podAlreadyStarted(sess) && isTransientSidecarError(err) {
		log.FromContext(ctx).Info("sidecar reconcile step failed transiently; retrying",
			"session", sess.Namespace+"/"+sess.Name, "sidecar", ref, "step", step, "err", err.Error())
		return ctrl.Result{}, fmt.Errorf("%s: %w", step, err)
	}
	return r.markBootFailed(ctx, sess, reason, fmt.Sprintf("%s: %v", step, err))
}

// isTransientSidecarError reports whether err is an apiserver or connection
// failure that a later retry can clear. The use_token check's indeterminate
// outcome is never transient here: it is an authorization verdict that fails
// closed, not an apiserver blip.
func isTransientSidecarError(err error) bool {
	var authzErr *sidecarTokenAuthzUnavailableError
	if stderrors.As(err, &authzErr) {
		return false
	}
	return errors.IsServiceUnavailable(err) ||
		errors.IsServerTimeout(err) ||
		errors.IsTimeout(err) ||
		errors.IsTooManyRequests(err) ||
		errors.IsInternalError(err) ||
		errors.IsUnexpectedServerError(err) ||
		errors.IsConflict(err) ||
		utilnet.IsConnectionRefused(err) ||
		utilnet.IsConnectionReset(err) ||
		utilnet.IsProbableEOF(err) ||
		stderrors.Is(err, context.DeadlineExceeded)
}
