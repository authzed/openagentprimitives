// pkg/controllers/agentsession/sleep.go
//
// Sleep decision for parked sessions: an Idle channel session, or one waiting
// on a time budget extension, that has sat beyond its configured sleepAfter
// grace has its sandbox pods reaped (unlike a Failed/Succeeded terminal reap,
// the AgentSession itself stays parked — an inbound message or a grant
// re-hydrates fresh pods).
package agentsession

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
)

// sandboxProvisioningDesired reports whether the reconciler should (re)create
// this session's bundle SpiceboxSessions on this pass. True only for Pending
// (booting) and Running (an active turn). Every parked phase stays false —
// Idle and AwaitingBudgetExtension (slept or merely warm), AwaitingRetry,
// AwaitingCredentials, and AwaitingDecision (mid-turn: the runner already
// provisioned pods during the Pending pass that started the turn, so this only
// means "don't re-provision," not "tear down") — as do the terminal phases
// Succeeded/Failed. This only gates (re)creation; it never deletes — a
// session that already has pods from a prior Pending/Running pass keeps them
// until an explicit reap (sleep-due or terminal) tears them down. A parked
// session re-provisions on the next reconcile after it transitions back to
// Pending (wake, e.g.).
func sandboxProvisioningDesired(phase string) bool {
	return phase == spiceboxv1alpha1.AgentSessionPhasePending ||
		phase == spiceboxv1alpha1.AgentSessionPhaseRunning
}

// sleepClock returns when the session's sleep grace began, nil when its phase
// does not sleep or the clock has not started. A time budget park is timed from
// the runner's condition, as its deadline is; until that is True the runner may
// still be finishing the park, so its pod must not be reaped.
func sleepClock(sess *spiceboxv1alpha1.AgentSession) *metav1.Time {
	switch sess.Status.Phase {
	case spiceboxv1alpha1.AgentSessionPhaseIdle:
		return sess.Status.LastIdleAt
	case spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension:
		parked := conditions.Find(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension)
		if parked != nil && parked.Status == metav1.ConditionTrue {
			return &parked.LastTransitionTime
		}
	}
	return nil
}

// idleSleepDue reports whether a parked session is past its sleep grace and not
// already slept. Pure so the boundary (disabled, no clock, already slept,
// within/past grace) is table-testable. remaining is the time until the
// sleep becomes due when within grace.
func idleSleepDue(sleptAt, parkedSince *metav1.Time, sleepAfter time.Duration, now time.Time) (bool, time.Duration) {
	if sleepAfter <= 0 || sleptAt != nil || parkedSince == nil {
		return false, 0
	}
	if remaining := sleepAfter - now.Sub(parkedSince.Time); remaining > 0 {
		return false, remaining
	}
	return true, 0
}

// reconcileSleep evaluates the sleep condition for a parked AgentSession: a
// channel-attached one in phase=Idle, or one in AwaitingBudgetExtension (see
// sleepClock). Modeled on reconcileArchive. When past SleepAfter (and not
// already slept), it reaps all session pods, records the Sleep lifecycle event,
// and stamps status.SleptAt — the phase does not change. Returns (slept,
// requeueAfter, err). Preconditions: the caller confirmed that nothing is
// waiting to resume the session (for Idle, sess.Spec.InputChannel != nil and
// !shouldWake(sess); for a budget park, no grant).
func (r *Reconciler) reconcileSleep(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, class *spiceboxv1alpha1.AgentClass) (bool, time.Duration, error) {
	// Evidence outranks GC. Archiving or reaping a held session would let the
	// forensic subject expire on a timer, which is exactly the failure mode that
	// ruled out reusing Failed + FailedSandboxReapGrace for this.
	//
	// This is a deliberate re-query, not a cache-miss to optimize away: a
	// SessionHold can be created after Reconcile's own earlier reconcileHold
	// check already ran this pass, so only a lookup taken at THIS sweep's own
	// moment can see it. Passing down the hold reconcileHold already resolved
	// would reintroduce the race this guard exists to close.
	hold, herr := r.activeHoldFor(ctx, sess)
	if herr != nil {
		return false, 0, herr
	}
	if hold != nil {
		return false, 0, nil
	}

	sleepAfter := r.DefaultSessionSleepAfter
	if class != nil && class.Spec.Channels != nil && class.Spec.Channels.SleepAfter.Duration > 0 {
		sleepAfter = class.Spec.Channels.SleepAfter.Duration
	}
	due, remaining := idleSleepDue(sess.Status.SleptAt, sleepClock(sess), sleepAfter, r.now())
	if !due {
		return false, remaining, nil // remaining==0 when disabled/already-slept/no-clock
	}
	// Reap first: SleptAt says the pods are gone and stops any further reap, so
	// stamping it ahead of a reap that then fails would strand them.
	if _, err := r.reapSessionPods(ctx, sess); err != nil {
		return false, 0, err // already logged inside; retry
	}
	// Record the transition in the lifecycle log/state (Slept=true), then stamp
	// the CR marker. applyEvent persists the folded state.
	if err := r.applyEvent(ctx, sess, lifecyclecore.Sleep{}); err != nil {
		return false, 0, fmt.Errorf("apply Sleep event: %w", err)
	}
	sess.Status.SleptAt = &metav1.Time{Time: r.now()}
	if err := r.applyStatus(ctx, sess); err != nil {
		return false, 0, fmt.Errorf("stamp SleptAt: %w", err)
	}
	return true, 0, nil
}
