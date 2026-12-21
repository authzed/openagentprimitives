package agentsession

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
)

// sidecarTransientRetryCap bounds how long a running session keeps retrying a
// sidecar setup step that fails transiently. It is measured from the
// SidecarSetupRetrying condition's lastTransitionTime, so it counts from the
// first failed pass, not from the latest one. Past it the error is treated as
// lasting, and the session fails the way a pre-start failure does.
const sidecarTransientRetryCap = 10 * time.Minute

// sidecarSetupRetry is one sidecar setup step that failed transiently on a
// running session during this reconcile, and is retried on a later one.
type sidecarSetupRetry struct {
	ref  string
	step string
	err  error
}

// sidecarStepFailed decides what a failed sidecar setup step (writing the
// per-session credential Secret, reconciling the separate sidecar pod) does to
// the session.
//
// Once the runner has started, a transient error is retried: a blip must not
// end a session that is already serving, and the sidecar keeps running on the
// value it was created with in the meantime. retry is non-nil and the caller
// carries on with the rest of the reconcile, so runner reflection and crash
// detection still run; the error is recorded on the SidecarSetupRetrying
// condition and returned at the end of the pass for a backed-off retry.
//
// Otherwise the session fails and retry is nil; the caller returns res, err.
// That covers a failure before the runner exists (nothing else can relay it),
// a failure that does not clear by asking again — a credential that is
// missing, expired or revoked, an indeterminate use_token check (which fails
// closed), a pod spec that cannot be built — and a transient error that has
// lasted past sidecarTransientRetryCap. Each fails with the same reason and
// message shape: "<step>: <cause>".
//
// step names what failed, including the sidecar ref.
func (r *Reconciler) sidecarStepFailed(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, ref, step, reason string, err error) (retry *sidecarSetupRetry, res ctrl.Result, ferr error) {
	logger := log.FromContext(ctx)
	if podAlreadyStarted(sess) && isTransientSidecarError(err) {
		cond := conditions.Find(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying)
		if cond == nil || cond.Status != metav1.ConditionTrue ||
			r.now().Sub(cond.LastTransitionTime.Time) < sidecarTransientRetryCap {
			logger.Info("sidecar setup step failed transiently; retrying",
				"session", sess.Namespace+"/"+sess.Name, "sidecar", ref, "step", step, "err", err.Error())
			return &sidecarSetupRetry{ref: ref, step: step, err: err}, ctrl.Result{}, nil
		}
		logger.Info("sidecar setup step still failing past the retry cap; failing the session",
			"session", sess.Namespace+"/"+sess.Name, "sidecar", ref, "step", step,
			"retryingSince", cond.LastTransitionTime.Time, "cap", sidecarTransientRetryCap, "err", err.Error())
	}
	res, ferr = r.markBootFailed(ctx, sess, reason, fmt.Sprintf("%s: %v", step, err))
	return nil, res, ferr
}

// keepObservedSidecarState carries the previous pass's observations for a
// sidecar whose setup step is being retried onto this pass's freshly resolved
// entry, so a retry leaves the status snapshot — the pod IP the runner dials,
// the token hash a rotation is detected against, a recorded pod failure — as
// it was, instead of reporting the sidecar gone or its rotation done.
func keepObservedSidecarState(rt *spiceboxv1alpha1.ResolvedSidecarToolbox, prior []spiceboxv1alpha1.ResolvedSidecarToolbox) {
	for _, p := range prior {
		if p.Ref != rt.Ref {
			continue
		}
		rt.SidecarPodIP = p.SidecarPodIP
		rt.SecretTokenHash = p.SecretTokenHash
		rt.PodFailure = p.PodFailure
		return
	}
}

// recordSidecarSetupRetries writes the SidecarSetupRetrying condition for this
// pass: True naming each retried step while any is failing, False once none
// is (only when the condition was already present). lastTransitionTime is set
// from the reconcile clock on a change of status and kept otherwise, so it
// marks when the retrying began. A Warning Event is emitted when retrying
// starts. Status is persisted at once when the condition changed, so a later
// early return in this pass cannot lose it — the retry cap reads it.
func (r *Reconciler) recordSidecarSetupRetries(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, retries []sidecarSetupRetry) error {
	prior := conditions.Find(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying)
	var next metav1.Condition
	if len(retries) > 0 {
		parts := make([]string, 0, len(retries))
		for _, rt := range retries {
			parts = append(parts, fmt.Sprintf("%s: %v", rt.step, rt.err))
		}
		next = metav1.Condition{
			Type:   spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying,
			Status: metav1.ConditionTrue,
			Reason: spiceboxv1alpha1.ReasonSidecarSetupTransientError,
			Message: fmt.Sprintf("retrying after a transient error (the session fails if it lasts %s): %s",
				sidecarTransientRetryCap, strings.Join(parts, "; ")),
		}
	} else {
		if prior == nil || prior.Status == metav1.ConditionFalse {
			return nil
		}
		next = metav1.Condition{
			Type:    spiceboxv1alpha1.AgentSessionConditionSidecarSetupRetrying,
			Status:  metav1.ConditionFalse,
			Reason:  spiceboxv1alpha1.ReasonSidecarSetupRecovered,
			Message: "every sidecar setup step succeeded",
		}
	}
	if prior != nil && prior.Status == next.Status && prior.Reason == next.Reason && prior.Message == next.Message {
		return nil
	}
	startedRetrying := next.Status == metav1.ConditionTrue && (prior == nil || prior.Status != metav1.ConditionTrue)
	// SetStatusCondition keeps the existing lastTransitionTime when the status
	// is unchanged and takes this one only on a transition.
	next.LastTransitionTime = metav1.NewTime(r.now())
	conditions.Set(sess, &sess.Status.Conditions, next)
	if startedRetrying && r.Recorder != nil {
		r.Recorder.Event(sess, corev1.EventTypeWarning, spiceboxv1alpha1.ReasonSidecarSetupTransientError, next.Message)
	}
	if err := r.applyStatus(ctx, sess); err != nil {
		return fmt.Errorf("record sidecar setup retry on session status: %w", err)
	}
	return nil
}

// sidecarRetryError joins this pass's retried sidecar steps into the error the
// reconcile returns, so controller-runtime retries with backoff.
func sidecarRetryError(retries []sidecarSetupRetry) error {
	errs := make([]error, 0, len(retries))
	for _, rt := range retries {
		errs = append(errs, fmt.Errorf("%s: %w", rt.step, rt.err))
	}
	return stderrors.Join(errs...)
}

// isTransientSidecarError reports whether err is a failure that a later retry
// can clear: the apiserver being unavailable, timing out or throttling, a write
// conflict, or a timed-out, refused, reset or lost connection — to the
// apiserver, or to the issuer of an externally minted credential (a
// federation exchange, a GitHub App installation token).
//
// An explicit answer is never transient. A credential the issuer refused —
// revoked, forbidden, invalid — fails the session, and so does any other
// apiserver status: InternalError and UnexpectedServerError are left out
// because a failing admission webhook produces them, and that does not clear
// by asking again. The use_token check's indeterminate outcome is never
// transient either: it is an authorization verdict that fails closed.
//
// Retrying a failed credential resolve does not suspend the use_token check:
// while it is retried, materializeSidecarSecret checks the value the sidecar
// already holds (recheckHeldSidecarCredential), so a grant revoked during an
// issuer outage still fails the session on the next pass.
func isTransientSidecarError(err error) bool {
	var authzErr *sidecarTokenAuthzUnavailableError
	if stderrors.As(err, &authzErr) {
		return false
	}
	return errors.IsServiceUnavailable(err) ||
		errors.IsServerTimeout(err) ||
		errors.IsTimeout(err) ||
		errors.IsTooManyRequests(err) ||
		errors.IsConflict(err) ||
		utilnet.IsConnectionRefused(err) ||
		utilnet.IsConnectionReset(err) ||
		utilnet.IsProbableEOF(err) ||
		utilnet.IsTimeout(err) ||
		utilnet.IsHTTP2ConnectionLost(err) ||
		stderrors.Is(err, context.DeadlineExceeded)
}
