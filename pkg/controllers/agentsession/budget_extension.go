// pkg/controllers/agentsession/budget_extension.go
//
// The operator's half of extending a session's time budget. When a session has
// used its budget.maxDuration, the runner publishes a request to the owners,
// parks the session in AwaitingBudgetExtension and exits. channelsd records an
// owner's answer in status.budgetExtensions. reconcileBudgetExtension acts on
// that answer, or on its absence: a grant respawns the runner, which reads the
// larger cap; a decline or no answer within BudgetExtensionDeadline fails the
// session, as reaching maxDuration did before there was anyone to ask.
//
// The phase alone does not say the park is complete. The runner logs the ask
// before it writes status, and the operator projects the phase from that log,
// so a session can read as parked while status.budgetExtensionAsks still names
// the previous ask. The runner-written AwaitingBudgetExtension condition lands
// with the counter, so nothing here trusts the counter until it is True.
//
// That condition also outlives the phase: only a grant or a failure ends the
// park, so it stays True through a hold or a credential wait and the park
// resumes afterwards (resumeBudgetExtensionPark).
package agentsession

import (
	"context"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
)

const (
	// budgetExtensionParkWindow is how long a runner may take between logging
	// its ask and recording the park on status. The two writes are adjacent, so
	// a longer gap means the runner died between them.
	budgetExtensionParkWindow = 2 * time.Minute
	// budgetExtensionDeliveryWindow is how long channelsd may take to record the
	// prompt as pending. Past it nobody was asked, and waiting out the full
	// deadline would be a day of silence.
	budgetExtensionDeliveryWindow = 2 * time.Minute
	// budgetExtensionParkRequeue is the recheck while a park is unfinished.
	budgetExtensionParkRequeue = 5 * time.Second
	// budgetExtensionHoldRequeue is the recheck while an evidence hold keeps a
	// session from being failed.
	budgetExtensionHoldRequeue = time.Minute
)

// publishedBudgetExtensionOffer is the value of status.budgetExtensionOffer for
// a resolved offer, nil when the session's owners are not to be asked; the
// runner then fails at maxDuration instead of parking.
func publishedBudgetExtensionOffer(sess *spiceboxv1alpha1.AgentSession, offer time.Duration) *metav1.Duration {
	// A delegated child follows its root's cap. The resolver already offers it
	// nothing, but only once the root's own settings are resolved.
	_, delegated := sess.ParentRef()
	// The goal dispatcher ends a run on its own wall-clock bound, so more
	// run-time could not keep it going.
	goalRun := sess.Spec.GoalExecution != nil
	if delegated || goalRun || offer <= 0 {
		return nil
	}
	return &metav1.Duration{Duration: offer}
}

// reconcileBudgetExtension acts on a session parked in AwaitingBudgetExtension:
// it resumes a granted one, fails one whose park is over, and otherwise leaves
// it parked until the next thing to check, shedding its pods once it has been
// parked for class's sleepAfter. done is false only when sess is not parked
// there; otherwise sess has been persisted and the caller must return res and
// err without writing it again.
//
// It runs once settings are resolved with the grant included, and ahead of the
// sidecar and detector steps, which would re-create the pods it shed. The
// failures do not need that and are also checked early in the pass, by
// failEndedBudgetExtension; they are checked again here for a park that resumed
// in this pass.
func (r *Reconciler) reconcileBudgetExtension(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, class *spiceboxv1alpha1.AgentClass) (done bool, res ctrl.Result, err error) {
	if sess.Status.Phase != spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension {
		return false, ctrl.Result{}, nil
	}
	failed, recheck, err := r.failEndedBudgetExtension(ctx, sess)
	if err != nil || failed {
		return true, ctrl.Result{}, err
	}
	if d := openBudgetExtensionDecision(sess); d != nil && d.Outcome == spiceboxv1alpha1.BudgetExtensionGranted {
		res, err = r.resumeWithGrant(ctx, sess, d)
		return true, res, err
	}
	sess.Status.ObservedGeneration = sess.Generation
	if err := r.applyStatus(ctx, sess); err != nil {
		return true, ctrl.Result{}, err
	}
	_, shedAfter, err := r.reconcileSleep(ctx, sess, class)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if shedAfter > 0 && shedAfter < recheck {
		recheck = shedAfter
	}
	return true, ctrl.Result{RequeueAfter: recheck}, nil
}

// openBudgetExtensionDecision returns the owners' answer to the ask sess is
// parked on, nil while there is none or the park is unfinished. Until the
// runner's condition is True the ask counter still names the previous ask.
func openBudgetExtensionDecision(sess *spiceboxv1alpha1.AgentSession) *spiceboxv1alpha1.BudgetExtensionDecision {
	if !spiceboxv1alpha1.BudgetExtensionOpen(sess) {
		return nil
	}
	return spiceboxv1alpha1.BudgetExtensionDecisionFor(sess, spiceboxv1alpha1.BudgetExtensionRequestRef(sess))
}

// failEndedBudgetExtension fails a parked session whose park is over without a
// grant: the owners declined, nobody answered in time, or the request never
// reached them. It reads only the session's own status, so Reconcile calls it
// ahead of the AgentClass and settings gates; a class deleted during the park
// must not strand the session.
//
// When it does not fail the session, recheck is when to look again, zero if
// the session is not parked or has a grant waiting. The caller persists sess,
// which may carry a newly started park clock.
//
// Phase and failure fields are set explicitly, not left to the lifecycle fold,
// and a decision is matched by its request ref: with no log configured the fold
// knows only the CR's phase, and cannot tell an old answer from a current one.
func (r *Reconciler) failEndedBudgetExtension(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (failed bool, recheck time.Duration, err error) {
	if sess.Status.Phase != spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension {
		return false, 0, nil
	}
	now := r.now()
	parked := conditions.Find(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension)
	if parked == nil || parked.Status != metav1.ConditionTrue {
		if sess.Status.BudgetExtensionParkStartedAt == nil {
			sess.Status.BudgetExtensionParkStartedAt = &metav1.Time{Time: now}
		}
		if now.Sub(sess.Status.BudgetExtensionParkStartedAt.Time) < budgetExtensionParkWindow {
			return false, budgetExtensionParkRequeue, nil
		}
		// Not a BudgetExtensionTimedOut: the counter still names the previous
		// ask, and the fold ignores an answer to an ask that is not the newest.
		return r.failParked(ctx, sess, lifecyclecore.RunDurationExceeded{}, spiceboxv1alpha1.ReasonAgentSessionBudget,
			"the extension request could not be completed")
	}
	sess.Status.BudgetExtensionParkStartedAt = nil

	ask := sess.Status.BudgetExtensionAsks
	if d := openBudgetExtensionDecision(sess); d != nil {
		if d.Outcome == spiceboxv1alpha1.BudgetExtensionGranted {
			return false, 0, nil
		}
		return r.failParked(ctx, sess, lifecyclecore.BudgetExtensionDeclined{Ask: ask}, spiceboxv1alpha1.ReasonAgentSessionBudget,
			"an owner declined to extend the time budget")
	}

	waited := now.Sub(parked.LastTransitionTime.Time)
	if waited >= spiceboxv1alpha1.BudgetExtensionDeadline {
		return r.failParked(ctx, sess, lifecyclecore.BudgetExtensionTimedOut{Ask: ask}, spiceboxv1alpha1.ReasonBudgetExtensionTimedOut,
			fmt.Sprintf("no owner answered within %s", spiceboxv1alpha1.FormatBudgetDuration(spiceboxv1alpha1.BudgetExtensionDeadline)))
	}
	ref := spiceboxv1alpha1.BudgetExtensionRequestRef(sess)
	delivered := slices.ContainsFunc(sess.Status.PendingInteractions, func(p spiceboxv1alpha1.PendingInteraction) bool {
		return p.RequestID == ref
	})
	if delivered {
		return false, spiceboxv1alpha1.BudgetExtensionDeadline - waited, nil
	}
	if waited < budgetExtensionDeliveryWindow {
		return false, budgetExtensionDeliveryWindow - waited, nil
	}
	return r.failParked(ctx, sess, lifecyclecore.BudgetExtensionTimedOut{Ask: ask}, spiceboxv1alpha1.ReasonAgentSessionBudget,
		"the extension request could not be delivered")
}

// resumeWithGrant returns the session to Pending. The runner starts on a later
// pass, after settings are resolved again with the grant included.
//
// The BudgetExtensionPending condition is channelsd's, which cleared it with
// the decision, so it is not written here.
func (r *Reconciler) resumeWithGrant(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, d *spiceboxv1alpha1.BudgetExtensionDecision) (ctrl.Result, error) {
	ask := sess.Status.BudgetExtensionAsks
	log.FromContext(ctx).Info("time budget extended; resuming the session",
		"session", sess.Namespace+"/"+sess.Name, "ask", ask, "amount", d.Amount.Duration.String(), "decidedBy", d.DecidedBy)
	if err := r.applyEvent(ctx, sess, lifecyclecore.BudgetExtensionGranted{Ask: ask}); err != nil {
		return ctrl.Result{}, err
	}
	sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhasePending
	// As a wake does: the Pending pass provisions pods again, and a leftover
	// marker would keep them from ever being shed in a later park or idle period.
	sess.Status.SleptAt = nil
	// The parked runner's cap, which the time used may be well past. The session
	// can be Running before the next runner reports its own, and until then
	// reconcileRunDuration must have nothing to compare with.
	sess.Status.EnforcedMaxDuration = nil
	conditions.SetFalse(sess, &sess.Status.Conditions,
		spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension,
		spiceboxv1alpha1.ReasonBudgetExtensionGranted, "")
	return r.respawnParkedRunner(ctx, sess)
}

// failParked ends the session as over budget, unless an evidence hold names it.
// Failed is final, so a held session waits; only a lookup taken now can see a
// hold created since this reconcile started (see reconcileRunDuration). Its
// results are failEndedBudgetExtension's.
//
// parkReason is the reason the AwaitingBudgetExtension condition ends with.
// channelsd reads there whether the owners did not answer in time.
func (r *Reconciler) failParked(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, ev lifecyclecore.Event, parkReason, why string) (failed bool, recheck time.Duration, err error) {
	hold, err := r.activeHoldFor(ctx, sess)
	if err != nil {
		return false, 0, err
	}
	if hold != nil {
		return false, budgetExtensionHoldRequeue, nil
	}
	msg := "MaxDurationExceeded: " + why
	log.FromContext(ctx).Info("failing a session parked on its time budget",
		"session", sess.Namespace+"/"+sess.Name, "ask", sess.Status.BudgetExtensionAsks, "why", why)
	sess.Status.ObservedGeneration = sess.Generation
	sess.Status.BudgetExtensionParkStartedAt = nil
	conditions.SetFalse(sess, &sess.Status.Conditions,
		spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension,
		parkReason, msg)
	if err := r.failSessionByOperator(ctx, sess, ev, spiceboxv1alpha1.ReasonAgentSessionBudget, msg); err != nil {
		return false, 0, err
	}
	return true, 0, nil
}

// resumeBudgetExtensionPark returns a session to AwaitingBudgetExtension when
// its park was interrupted rather than ended. An evidence hold and a missing
// credential each move a parked session to a phase of their own; when that is
// over, the owners' answer is still owed, against the original deadline. The
// session must not reach the runner start instead: its runner would be over
// budget, or would miss a grant already recorded.
//
// The phase is set here and not by the lifecycle machine. Held, Released,
// CredsMissing and CredsLinked order at the START of the runner's turn, ahead of
// the BudgetExtensionAsked logged at its end, so whatever happened since, the
// log folds to AwaitingBudgetExtension. That makes Released a no-op (the fold
// is not Held) and leaves the CR on Held; setting the phase the log already
// names is what brings the two back into agreement.
func resumeBudgetExtensionPark(sess *spiceboxv1alpha1.AgentSession) {
	// An unfinished park counts as well: its clock keeps running, so a runner
	// that was reaped part way through is reported instead of started again.
	unfinished := sess.Status.BudgetExtensionParkStartedAt != nil && !isTerminalPhase(sess.Status.Phase)
	if unfinished || spiceboxv1alpha1.BudgetExtensionOpen(sess) {
		sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension
	}
}
