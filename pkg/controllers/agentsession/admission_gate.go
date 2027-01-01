// pkg/controllers/agentsession/admission_gate.go
//
// The reconciler's half of whole-set admission. The admitter decides WHO may
// start (Admitted=True); this file makes the reconciler honour that decision —
// a booting session creates none of its pods until admitted — and hands
// admission back (Admitted=False/Reclaimed) at the moment its pods are
// reclaimed, so the admitter never counts capacity a session no longer holds.
// Its safety net hands admission back too (Admitted=False/PlacementMismatch)
// when an admitted set the scheduler cannot place would otherwise hold its
// placed half while the rest waits.
package agentsession

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/admission"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
)

// awaitingAdmission reports whether this pass must create none of the
// session's pods because it is booting and not yet admitted.
//
// Only a BOOTING session (Pending, or not yet phased) waits. Every pod a
// session owns is created on a booting pass — a parked phase never provisions
// (sandboxProvisioningDesired), and a Running or AwaitingDecision session
// reached that phase through a Pending pass that was already admitted. So
// gating boot alone keeps the invariant "no pod without Admitted=True", while
// a session that was already running when admission was switched on (no
// Admitted condition at all) keeps reconciling its live pods instead of
// freezing mid-turn.
//
// A warm wake — Idle back to Pending while still Admitted=True — is not
// gated: the session never gave up its place, so it provisions at once.
//
// Nor is a session that booted before admission was switched on
// (admission.PreAdmission): it already has pods, so gating it would leave
// them up while it waited for a second copy of its set. It is let through,
// with no Queued marker, and the admitter adopts it as a holder.
func (r *Reconciler) awaitingAdmission(sess *spiceboxv1alpha1.AgentSession) bool {
	if !r.AdmissionEnabled || admission.IsAdmitted(sess) || admission.PreAdmission(sess) {
		return false
	}
	return sess.Status.Phase == "" || sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhasePending
}

// wakeAwaitsAdmission reports whether sess has a pending wake that must rejoin
// its line before anything is provisioned: admission is on, and the session
// neither holds admission nor is a pre-admission session with pods still up.
// That is a cold wake — the session's pods were reaped when it slept, was
// archived or was released — as opposed to a warm one, which never gave up its
// place.
func (r *Reconciler) wakeAwaitsAdmission(sess *spiceboxv1alpha1.AgentSession) bool {
	return r.AdmissionEnabled && shouldWake(sess) && !admission.IsAdmitted(sess) && !admission.PreAdmission(sess)
}

// waitForAdmission is the whole reconcile tail of a booting session that is
// not admitted: mark its arrival in line, give up once it has waited past the
// capacity-hold timeout, otherwise surface the wait and requeue. It creates
// nothing.
//
// The first gated pass of a wait stamps Admitted=False/Queued at now (see
// markQueued), and the wait is measured from admission.WaitingSince — that
// arrival time. A session parked for hours at a start-approval, identity or
// credential gate therefore gets a full window from the moment it actually
// joins the line, and so does one released back to it (a placement misfit or
// a reclaim followed by a cold wake), rather than the remainder of an earlier
// one.
//
// A negative --capacity-hold-timeout (hold disabled) means no give-up time:
// there is no pod whose ordinary readiness deadline could apply instead, so
// the session waits for admission with no CapacityHold notice.
func (r *Reconciler) waitForAdmission(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (ctrl.Result, error) {
	r.markQueued(sess)
	timeout := r.effectiveCapacityHoldTimeout()
	since := admission.WaitingSince(sess)
	until := since.Add(timeout)
	if timeout > 0 && r.now().After(until) {
		log.FromContext(ctx).Info("session waited past the capacity-hold timeout without admission; failing",
			"session", sess.Namespace+"/"+sess.Name, "class", sess.Spec.Class,
			"waitingSince", since.UTC().Format(time.RFC3339), "timeout", timeout.String())
		r.expireCapacityHold(sess, timeout)
		return r.markBootFailed(ctx, sess, spiceboxv1alpha1.ReasonAgentSessionBundleFail,
			admissionWaitExpiredMessage(timeout))
	}
	requeue := capacityHoldRequeue
	if timeout > 0 {
		r.syncAdmissionHold(sess, until)
		// Wake for the give-up time itself rather than up to a requeue late.
		if remaining := until.Sub(r.now()); remaining > 0 && remaining < requeue {
			requeue = remaining + time.Second
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, r.applyStatus(ctx, sess)
}

// markQueued records, on sess, that it has reached the admission gate:
// Admitted=False/Queued with now as the transition time, unless it already
// carries that marker (a later pass of the same wait keeps the original
// arrival). The admitter considers only queued sessions, so this marker is
// what puts a session in line; a session parked or blocked before the gate
// never carries it and never reserves anything. The caller persists it.
//
// The transition time is set explicitly rather than left to
// meta.SetStatusCondition, which keeps the old time on a False→False change:
// a session released earlier (Reclaimed, PlacementMismatch) arrives in line
// again now, not at its release.
func (r *Reconciler) markQueued(sess *spiceboxv1alpha1.AgentSession) {
	if admission.IsQueued(sess) {
		return
	}
	now := metav1.NewTime(r.now())
	conditions.Set(sess, &sess.Status.Conditions, metav1.Condition{
		Type:               spiceboxv1alpha1.AgentSessionConditionAdmitted,
		Status:             metav1.ConditionFalse,
		Reason:             spiceboxv1alpha1.ReasonAdmissionQueued,
		Message:            "waiting in line for cluster capacity",
		LastTransitionTime: now,
	})
	conditions.Find(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted).LastTransitionTime = now
}

// admissionWaitExpiredMessage is the Failed condition message when a session
// waited unadmitted past the capacity-hold timeout. No pod was ever created,
// so unlike capacityHoldExpiredMessage there is no scheduler detail to quote.
func admissionWaitExpiredMessage(waited time.Duration) string {
	return fmt.Sprintf("session waited %s in line for cluster capacity and none freed up; none of its pods were created", waited)
}

// releaseAdmissionOnReclaim records, on sess, that the session's pods are being
// reclaimed: Admitted True→False/Reclaimed. The caller persists it in the same
// status write that records the reclaim, and calls it before marking the
// session slept or Held. A session that is neither Admitted=True nor (with
// admission on) pre-admission is left untouched — admission off, or never
// admitted — so no condition appears on sessions that never had one.
//
// A pre-admission session not yet adopted gets the release too: once its
// pods are gone, a wake that clears SleptAt would otherwise make it look
// pre-admission again and let it past the gate with nothing reserved.
// Reports whether it changed sess.
func (r *Reconciler) releaseAdmissionOnReclaim(sess *spiceboxv1alpha1.AgentSession) bool {
	if !admission.IsAdmitted(sess) && (!r.AdmissionEnabled || !admission.PreAdmission(sess)) {
		return false
	}
	r.setAdmissionReclaimed(sess)
	return true
}

// SupersedeAndHandOver marks parent superseded by childName and, when parent
// holds admission, offers that admission to the child in the same status
// write: Admitted True → False/HandedOver. The admitter reads the pair —
// status.supersededBy naming the child, and the HandedOver condition — as
// "this room is owed to that session", keeps it out of the line's reach, and
// admits the child with it when the child reaches the gate (see
// admitter/handover.go). One write, so there is no moment at which the parent
// is superseded but its admission is neither still its own nor on offer.
//
// Only a parent the admitter counts as a holder hands anything over: admitted
// (or pre-admission, with its pods still up) and not terminal. A slept,
// archived or failed parent holds nothing, and its replacement joins the line
// like any new session.
//
// Whether the parent holds admission is read uncached. This reconciler is the
// only writer that takes a session's admission away, and a cache still
// showing Admitted=True after its own release landed would offer a room that
// has already gone back to the line.
func (r *Reconciler) SupersedeAndHandOver(ctx context.Context, parent *spiceboxv1alpha1.AgentSession, childName string) error {
	if !r.AdmissionEnabled {
		return SupersedeParent(ctx, r.Client, parent, childName)
	}
	live := parent
	if r.APIReader != nil {
		var fresh spiceboxv1alpha1.AgentSession
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(parent), &fresh); err != nil {
			return fmt.Errorf("read %s/%s uncached before handing its admission over: %w", parent.Namespace, parent.Name, err)
		}
		live = &fresh
	}
	holds := !isTerminalPhase(live.Status.Phase) && (admission.IsAdmitted(live) || admission.PreAdmission(live))
	if !holds {
		return SupersedeParent(ctx, r.Client, live, childName)
	}
	log.FromContext(ctx).Info("handing the replaced session's admission to its replacement",
		"session", parent.Namespace+"/"+parent.Name, "class", parent.Spec.Class, "replacement", childName)
	now := metav1.NewTime(r.now())
	return supersedeParent(ctx, r.Client, live, childName, func(patched *spiceboxv1alpha1.AgentSession) {
		conditions.Set(patched, &patched.Status.Conditions, metav1.Condition{
			Type:               spiceboxv1alpha1.AgentSessionConditionAdmitted,
			Status:             metav1.ConditionFalse,
			Reason:             spiceboxv1alpha1.ReasonAdmissionHandedOver,
			Message:            fmt.Sprintf("replaced by %s, which is offered the admission this session held", childName),
			LastTransitionTime: now,
		})
	})
}

// neverProvisioned reports whether sess has been given nothing to run in: it
// is not admitted, and its status names no runner pod and no bundle
// SpiceboxSession (neither is ever cleared once set). That is a session still
// waiting in line for the first time, or held before it got there. It has no
// workspace either, since the claim is created with the first bundle.
func (r *Reconciler) neverProvisioned(sess *spiceboxv1alpha1.AgentSession) bool {
	if !r.AdmissionEnabled || admission.IsAdmitted(sess) || sess.Status.RunnerPodName != "" {
		return false
	}
	for _, b := range sess.Status.BundleSessions {
		if b.SpiceboxSessionName != "" {
			return false
		}
	}
	return true
}

// holdDecidedAtGate reports whether this pass must settle a SessionHold
// before the admission gate rather than at the hold step far below it: the
// session is waiting to be admitted, or it was parked Held from that wait and
// has still never been provisioned.
//
// The gate ends the pass for a waiting session, so without this a hold on one
// would not be seen until after it was admitted: it would keep its place,
// could be admitted while held, and its wait would run out while a human had
// deliberately frozen it. And a session parked from the wait must not fall
// through to the stages between the gate and the hold step on its way to
// being parked again.
func (r *Reconciler) holdDecidedAtGate(sess *spiceboxv1alpha1.AgentSession) bool {
	if r.awaitingAdmission(sess) {
		return true
	}
	return sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhaseHeld && r.neverProvisioned(sess)
}

// releaseAdmissionOnHold is releaseAdmissionOnReclaim for a session going
// Held, which must also take a session that is only WAITING out of its line:
// Admitted=False/Queued becomes False/Reclaimed, and its wait-in-line notice
// is released with it. The admitter considers only queued sessions, so this
// is what keeps a held session from being admitted; and the gate does not run
// for a Held phase, so its wait cannot expire while it is held. When the hold
// is released the session reaches the gate again and is queued afresh
// (markQueued), its wait measured from that arrival rather than from before
// it was held. Its place in line is unchanged: admission.JoinedAt is its
// creation or last wake, which a hold does not move — a hold is not the
// session's doing. Reports whether it changed sess.
func (r *Reconciler) releaseAdmissionOnHold(sess *spiceboxv1alpha1.AgentSession) bool {
	if r.releaseAdmissionOnReclaim(sess) {
		return true
	}
	if !r.AdmissionEnabled || !admission.IsQueued(sess) {
		return false
	}
	r.setAdmissionReclaimed(sess)
	r.releaseCapacityHoldFor(sess, spiceboxv1alpha1.ReasonCapacityHoldWaitingAdmission)
	return true
}

// releaseUnrecordedAdmission records Admitted=False/Reclaimed on a session
// that is resuming from a reap admission never saw — slept, archived or Held
// before admission was switched on, or while it was off — and so carries no
// Admitted condition. Its status still names the pods it had (RunnerPodName
// and BundleSessions are never cleared), so once the resume puts it back in a
// booting phase it would look pre-admission and pass the gate with nothing
// reserved. With the condition it queues like any cold wake. The caller
// persists it, in the same write as the resume.
//
// Inert with admission off, and on a session that already has an Admitted
// condition (its own reap released it). Reports whether it changed sess.
func (r *Reconciler) releaseUnrecordedAdmission(sess *spiceboxv1alpha1.AgentSession) bool {
	if !r.AdmissionEnabled || conditions.Find(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted) != nil {
		return false
	}
	r.setAdmissionReclaimed(sess)
	return true
}

// setAdmissionReclaimed writes Admitted=False/Reclaimed onto sess: it holds
// no admission, and is not in line until it next reaches the gate.
func (r *Reconciler) setAdmissionReclaimed(sess *spiceboxv1alpha1.AgentSession) {
	// r.now() for the transition time: admission.JoinedAt and WaitingSince
	// compare it against status.lastWakeAt, and the admitter orders the line
	// by them.
	conditions.Set(sess, &sess.Status.Conditions, metav1.Condition{
		Type:               spiceboxv1alpha1.AgentSessionConditionAdmitted,
		Status:             metav1.ConditionFalse,
		Reason:             spiceboxv1alpha1.ReasonAdmissionReclaimed,
		Message:            "the session gave up its admission or its place in line; it rejoins the line when it resumes",
		LastTransitionTime: metav1.NewTime(r.now()),
	})
}

// admissionMisfitGrace is how long an admitted session's bundle pod may stay
// unschedulable on a capacity shortfall before the session gives its pods back
// and returns to its line. The admitter's model said the whole set fits; a pod
// still unplaced this long later means the model was wrong (a pod it did not
// know about, a node draining), and holding the placed half while the rest
// waits is the hold-and-wait admission exists to end.
const admissionMisfitGrace = 2 * time.Minute

// placementMisfit reports whether this pass must release an admitted session
// whose set the scheduler could not place. stalled is the bundle stage's own
// scheduling-stall verdict (already false for a bundle that regressed
// mid-session, which the ordinary deadline handles).
//
// Only a capacity SHORTFALL counts, for the same reason only a shortfall is
// held (capacityShortfall): a pod blocked by a taint or a volume-affinity
// conflict would be re-admitted at once, fail to place again, and cycle
// forever with its waiting-timeout clock restarting at every release. Left
// alone, it keeps the ordinary readiness deadline and its specific failure
// message.
//
// A session admitted under an unknown capacity model
// (ReasonAdmittedUnknownCapacity) is skipped as well: no fit check admitted
// it, so a stall is not the model being wrong, and releasing it would only
// re-admit it at once into the same stall. Its pods keep the pod-level
// capacity hold and that hold's deadline.
func (r *Reconciler) placementMisfit(sess *spiceboxv1alpha1.AgentSession, stall schedulingStall, stalled bool) bool {
	if !r.AdmissionEnabled || !stalled || !admission.IsAdmitted(sess) {
		return false
	}
	if c := conditions.Find(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted); c.Reason == spiceboxv1alpha1.ReasonAdmittedUnknownCapacity {
		return false
	}
	booting := sess.Status.Phase == "" || sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhasePending
	return booting && capacityShortfall(stall.reason) && stall.pending >= admissionMisfitGrace
}

// releaseMisfit reaps an admitted session's pods and records
// Admitted=False/PlacementMismatch, so the admitter re-queues it. The release
// is written only after the reap succeeds — released while its pods still
// stood, the admitter would count their capacity twice. A failed reap or
// status write leaves the session admitted, and the next pass decides afresh
// from whatever still stands.
//
// The session keeps its place: admission.JoinedAt is its last wake (a cold
// wake re-joined the line then) or its creation, never an admission
// transition, so it re-joins at the front of its line (it was admitted
// fairly; the model was wrong, not the session). admission.WaitingSince
// restarts when it is queued again at the gate, so the capacity-hold timeout
// gives it a fresh window rather than the remainder of its first one.
//
// That fresh window is why the release is bounded by JoinedAt instead. A
// stall the admitter's model cannot see — a shortfall on the only nodes the
// pod tolerates, beside tainted nodes the model still counts — re-admits the
// session at once, stalls again, and releases again: WaitingSince and the
// bundle deadline both restart every cycle, so neither would ever fire. Once
// the session has been in line longer than the capacity-hold timeout since it
// joined, the release becomes the same failure the waiting timeout gives.
//
// The bundle stage's CapacityHold=True ("gives up at …") is released in the
// same write: its give-up time described pods that no longer exist, and left
// standing, every later stall would rewrite it into a fresh "queued" notice.
func (r *Reconciler) releaseMisfit(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, stall schedulingStall) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	timeout := r.effectiveCapacityHoldTimeout()
	joined := admission.JoinedAt(sess)
	expired := timeout > 0 && r.now().Sub(joined) > timeout
	logger.Info("admitted session's pods could not be placed; releasing them",
		"session", sess.Namespace+"/"+sess.Name, "class", sess.Spec.Class,
		"pod", stall.podName, "unschedulableFor", stall.pending.String(),
		"schedulerMessage", stall.reason, "joinedAt", joined.UTC().Format(time.RFC3339),
		"failingAfterCapacityHoldTimeout", expired)
	if _, err := r.reapSessionPods(ctx, sess); err != nil {
		return ctrl.Result{}, err // already logged inside reapSessionPods; retried next pass
	}
	conditions.Set(sess, &sess.Status.Conditions, metav1.Condition{
		Type:               spiceboxv1alpha1.AgentSessionConditionAdmitted,
		Status:             metav1.ConditionFalse,
		Reason:             spiceboxv1alpha1.ReasonAdmissionMisfit,
		Message:            fmt.Sprintf("%s could not be placed for %s (%s); its pods were released", stall.podName, stall.pending.Round(time.Second), strings.TrimSuffix(stall.reason, ".")),
		LastTransitionTime: metav1.NewTime(r.now()),
	})
	if expired {
		r.expireCapacityHold(sess, timeout)
		return r.markBootFailed(ctx, sess, spiceboxv1alpha1.ReasonAgentSessionBundleFail,
			capacityHoldExpiredMessage("sandbox bundle(s)", timeout, stall))
	}
	r.releaseCapacityHold(sess)
	if err := r.applyStatus(ctx, sess); err != nil {
		logger.Info("misfit: recording the admission release failed; will retry",
			"session", sess.Namespace+"/"+sess.Name, "class", sess.Spec.Class, "err", err.Error())
		return ctrl.Result{}, fmt.Errorf("record placement-mismatch release: %w", err)
	}
	return ctrl.Result{RequeueAfter: capacityHoldRequeue}, nil
}
