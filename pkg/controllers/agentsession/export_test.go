// pkg/controllers/agentsession/export_test.go
//
// Test-only exports for white-box unit tests in the agentsession_test package.
package agentsession

import (
	"context"
	stderrors "errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession/cosidecar"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/directcred"
)

// TerminalPodWaitReasonForTest exposes the unexported terminalPodWaitReason
// helper to agentsession_test. Test-only.
func TerminalPodWaitReasonForTest(pod *corev1.Pod) (reason, message string, ok bool) {
	return terminalPodWaitReason(pod)
}

// CollectCredentialSecretNamesForTest exposes the unexported
// collectCredentialSecretNames helper to agentsession_test so it can be
// tested directly. Test-only.
func CollectCredentialSecretNamesForTest(ctx context.Context, ai *spiceboxv1alpha1.AgentIdentity) []string {
	return collectCredentialSecretNames(ctx, ai)
}

// ApplyStatusForTest exposes the unexported applyStatus helper so integration
// tests in package agentsession_test can drive it directly without wiring a
// full controller-runtime manager. Test-only.
func (r *Reconciler) ApplyStatusForTest(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) error {
	return r.applyStatus(ctx, sess)
}

// WithReconcileOriginalForTest exposes the unexported withReconcileOriginal so
// agentsession_test can drive applyStatus the way Reconcile does — with the
// per-reconcile write state installed — instead of falling back to the
// read-the-server base. Test-only.
func WithReconcileOriginalForTest(ctx context.Context, original *spiceboxv1alpha1.AgentSession) context.Context {
	return withReconcileOriginal(ctx, original)
}

// ReconcileOriginalForTest exposes the unexported reconcileOriginal so
// agentsession_test can assert that the start-of-reconcile snapshot (the
// edge-detection baseline) survives intervening status writes. Test-only.
func ReconcileOriginalForTest(ctx context.Context) *spiceboxv1alpha1.AgentSession {
	return reconcileOriginal(ctx)
}

// MarkBootFailedForTest exposes the unexported markBootFailed so
// agentsession_test can drive the whole terminal-boot-failure transition —
// including the trigger-status report it makes on behalf of a session whose
// runner never came up — without standing up a full reconcile. Test-only.
func (r *Reconciler) MarkBootFailedForTest(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, reason, msg string) (ctrl.Result, error) {
	return r.markBootFailed(ctx, sess, reason, msg)
}

// ReconcileRunDurationForTest exposes the maxDuration backstop to
// agentsession_test, so the trigger-status answer it makes for a session the
// operator ends can be driven against the fixture reporter kind. Test-only.
func (r *Reconciler) ReconcileRunDurationForTest(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (bool, error) {
	return r.reconcileRunDuration(ctx, sess)
}

// ReconcileFailedTriggerForTest exposes the failed-session trigger backstop.
func (r *Reconciler) ReconcileFailedTriggerForTest(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) time.Duration {
	return r.reconcileFailedTrigger(ctx, sess)
}

// FailedTriggerAnswerWindowForTest is the backstop's answer window.
const FailedTriggerAnswerWindowForTest = failedTriggerAnswerWindow

// FailedTriggerAnswerTimeoutForTest and TriggerAnswerTimeoutForTest are the
// bounds on one backstop attempt and on one immediate answer.
const (
	FailedTriggerAnswerTimeoutForTest = failedTriggerAnswerTimeout
	TriggerAnswerTimeoutForTest       = triggerAnswerTimeout
)

// ReconcileExpirationForTest is ReconcileRunDurationForTest's counterpart for
// the wall-clock lifetime sweep. Test-only.
func (r *Reconciler) ReconcileExpirationForTest(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (bool, error) {
	transitioned, _, err := r.reconcileExpiration(ctx, sess)
	return transitioned, err
}

// SidecarPodFailureForTest exposes the unexported sidecarPodFailure classifier
// to agentsession_test. Test-only.
func SidecarPodFailureForTest(pod *corev1.Pod) *spiceboxv1alpha1.SidecarPodFailure {
	return sidecarPodFailure(pod)
}

// SidecarPodReadyDeadlineFailureForTest exposes the unexported not-Ready
// deadline classifier, and the deadline it measures against, to
// agentsession_test. Test-only.
func SidecarPodReadyDeadlineFailureForTest(pod *corev1.Pod, now time.Time) *spiceboxv1alpha1.SidecarPodFailure {
	return sidecarPodReadyDeadlineFailure(pod, now, sidecarReadyDeadline)
}

// SidecarPodRestartingFailureForTest exposes the unexported between-restarts
// crash-loop classifier. Test-only.
func SidecarPodRestartingFailureForTest(pod *corev1.Pod) *spiceboxv1alpha1.SidecarPodFailure {
	return sidecarPodRestartingFailure(pod)
}

// SidecarReadyDeadlineForForTest exposes the unexported per-pod deadline
// selection (capacity hold vs. sidecarReadyDeadline). Test-only.
func (r *Reconciler) SidecarReadyDeadlineForForTest(sess *spiceboxv1alpha1.AgentSession, pod *corev1.Pod) time.Duration {
	return r.sidecarReadyDeadlineFor(sess, pod)
}

// SidecarReadyDeadlineForTest is sidecarReadyDeadline. Test-only.
const SidecarReadyDeadlineForTest = sidecarReadyDeadline

// EnsureDetectorPodForTest exposes the unexported ensureDetectorPod so
// agentsession_test can assert the write ORDER (deny-all-egress policy before
// the detector pod) without an envtest apiserver. Test-only.
func (r *Reconciler) EnsureDetectorPodForTest(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, spec cosidecar.Spec, pod *corev1.Pod) error {
	return r.ensureDetectorPod(ctx, sess, spec, pod)
}

// CheckBrowserCatalogSizeForTest exposes checkBrowserCatalogSize. Test-only.
func CheckBrowserCatalogSizeForTest(refs []directcred.Ref) error {
	return checkBrowserCatalogSize(refs)
}

// IsBrowserCatalogTerminalForTest reports whether err is the catalog's
// permanent-misconfiguration class. Test-only.
func IsBrowserCatalogTerminalForTest(err error) bool {
	return stderrors.Is(err, errBrowserCatalogTerminal)
}

// CheckIdentityVerifiedForTest exposes checkIdentityVerified. Test-only.
func CheckIdentityVerifiedForTest(id *spiceboxv1alpha1.AgentIdentity, credName, tokenFingerprint string) error {
	return checkIdentityVerified(id, credName, tokenFingerprint)
}

// WatchedObjectRequestsForTest exposes the unexported watch mapping so an
// envtest can assert that a watched-object edit re-enqueues the session it
// must reach, without running a manager. Test-only.
func (r *Reconciler) WatchedObjectRequestsForTest(ctx context.Context, o client.Object) []reconcile.Request {
	return r.watchedObjectRequests(ctx, o)
}
