package admitter

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentstatus"
)

// A session that replaces another — a restart, a continuation, a takeover —
// takes over the admission its predecessor held instead of joining the back
// of the line in the middle of a conversation.
//
// Nothing about a handover is kept in memory. It is read, every pass, from
// three durable facts:
//
//   - the predecessor's status.supersededBy names the replacement. Only the
//     operator writes it (the AgentSession webhook pins it), and it holds one
//     name, so one predecessor has at most one heir: a second session claiming
//     the same spec.forkedFrom is not named and queues like anyone else.
//   - the predecessor's Admitted condition is False/HandedOver, written by the
//     AgentSession reconciler in the same status write as supersededBy, and
//     only when the predecessor held admission at that moment. A predecessor
//     that was asleep, archived or failed held nothing, has no such condition,
//     and offers nothing.
//   - the replacement's status.admissionHandover is unset. The admitter sets
//     it once, when it settles the handover either way, and never again.
//
// While all three hold the predecessor's room is OWED: the predecessor is
// counted as a holder, so the room and its cap slot stay out of the line's
// reach although the predecessor is terminal and its pods are being reaped.
// When the replacement reaches the gate, admission.Decide settles it ahead of
// the line: admitted with the room if its pod set fits, an ordinary candidate
// if not. That outcome is written to the replacement in ONE status patch —
// the Admitted condition and the handover record together, locked on the
// version this pass read — and from that patch on the predecessor is no
// longer counted. So exactly one of the two sessions holds the room at every
// instant a pass can observe, and a crash on either side of the patch leaves
// a state the next pass reads the same way.
//
// An offer does not stand for ever. A replacement parked at an approval or
// credential gate may not reach the line for hours, and the room must not sit
// empty for it: handoverWindow after the offer, the room goes back to the
// line and a late replacement queues normally. The offer also ends if the
// predecessor or the replacement is deleted — there is then no record to
// inherit from, or nobody to inherit.

// handoverWindow is how long a replaced session's room is kept for a
// replacement that has not reached the admission gate yet, measured from the
// HandedOver transition. A replacement is created before its predecessor is
// superseded and normally reaches the gate within seconds.
const handoverWindow = 2 * time.Minute

// offeredHandover is one predecessor whose admission is still owed to its
// replacement on this pass.
type offeredHandover struct {
	predecessor, successor *spiceboxv1alpha1.AgentSession
}

// handedOverAt returns when sess's admission was offered to its replacement,
// if it was.
func handedOverAt(sess *spiceboxv1alpha1.AgentSession) (time.Time, bool) {
	if sess.Status.SupersededBy == "" {
		return time.Time{}, false
	}
	c := meta.FindStatusCondition(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != spiceboxv1alpha1.ReasonAdmissionHandedOver {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Time, true
}

// offeredHandovers finds every admission still owed to a replacement: the
// predecessor handed it over less than handoverWindow ago, the session it
// names exists and names the predecessor back (spec.forkedFrom), and that
// session's handover has not been settled.
func offeredHandovers(sessions []spiceboxv1alpha1.AgentSession, now time.Time) []offeredHandover {
	byKey := make(map[types.NamespacedName]*spiceboxv1alpha1.AgentSession, len(sessions))
	for i := range sessions {
		byKey[client.ObjectKeyFromObject(&sessions[i])] = &sessions[i]
	}
	var out []offeredHandover
	for i := range sessions {
		pred := &sessions[i]
		at, ok := handedOverAt(pred)
		if !ok || !now.Before(at.Add(handoverWindow)) {
			continue
		}
		succ := byKey[types.NamespacedName{Namespace: pred.Namespace, Name: pred.Status.SupersededBy}]
		if succ == nil || succ.Spec.ForkedFrom != pred.Name || succ.Status.AdmissionHandover != nil {
			continue
		}
		out = append(out, offeredHandover{predecessor: pred, successor: succ})
	}
	return out
}

// inherit admits succ with the admission pred held: Admitted=True and the
// set-once handover record, in one status patch locked on the version of succ
// this pass read. Any other write to succ in between is a conflict, nothing
// lands, and the next pass decides again from what is there then.
func (r *Reconciler) inherit(ctx context.Context, succ, pred *spiceboxv1alpha1.AgentSession, now time.Time, known bool) error {
	reason, message := spiceboxv1alpha1.ReasonAdmissionInherited,
		fmt.Sprintf("Took over the admission held by %s, the session this one replaces.", pred.Name)
	if !known {
		// As for any admission under an unknown model: nothing proved the set
		// fits, so a later stall is not a misfit.
		reason = spiceboxv1alpha1.ReasonAdmittedUnknownCapacity
		message = fmt.Sprintf("Took over the admission held by %s; cluster capacity is unknown to the operator, so no fit check was made.", pred.Name)
	}
	original := succ.DeepCopy()
	meta.SetStatusCondition(&succ.Status.Conditions, metav1.Condition{
		Type:               spiceboxv1alpha1.AgentSessionConditionAdmitted,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: succ.Generation,
		LastTransitionTime: metav1.NewTime(now),
	})
	succ.Status.Admission = nil
	succ.Status.AdmissionHandover = &spiceboxv1alpha1.AdmissionHandover{
		From: pred.Name, Outcome: spiceboxv1alpha1.AdmissionHandoverInherited,
	}
	log.FromContext(ctx).Info("admission: a replacement session takes over its predecessor's admission",
		"session", succ.Namespace+"/"+succ.Name, "class", lineOf(succ), "predecessor", pred.Name)
	if err := agentstatus.WriteOwnedLocked(ctx, r.Client, succ, original, spiceboxv1alpha1.OwnerOperator); err != nil {
		log.FromContext(ctx).Info("admission: writing the inherited admission failed; the next pass decides again",
			"session", succ.Namespace+"/"+succ.Name, "class", lineOf(succ), "predecessor", pred.Name, "err", err.Error())
		return fmt.Errorf("inherit admission of %s for %s/%s: %w", pred.Name, succ.Namespace, succ.Name, err)
	}
	return nil
}

// declineHandover records, once, that succ did not take pred's admission
// over, and why. From then on pred's room is no longer kept for it. Locked on
// the version this pass read, like inherit.
func (r *Reconciler) declineHandover(ctx context.Context, succ, pred *spiceboxv1alpha1.AgentSession, why string) error {
	original := succ.DeepCopy()
	succ.Status.AdmissionHandover = &spiceboxv1alpha1.AdmissionHandover{
		From: pred.Name, Outcome: spiceboxv1alpha1.AdmissionHandoverNotInherited, Reason: why,
	}
	log.FromContext(ctx).Info("admission: a replacement session does not take over its predecessor's admission",
		"session", succ.Namespace+"/"+succ.Name, "class", lineOf(succ), "predecessor", pred.Name, "reason", why)
	if err := agentstatus.WriteOwnedLocked(ctx, r.Client, succ, original, spiceboxv1alpha1.OwnerOperator); err != nil {
		log.FromContext(ctx).Info("admission: recording the declined handover failed; the next pass decides again",
			"session", succ.Namespace+"/"+succ.Name, "class", lineOf(succ), "predecessor", pred.Name, "err", err.Error())
		return fmt.Errorf("record declined handover from %s on %s/%s: %w", pred.Name, succ.Namespace, succ.Name, err)
	}
	return nil
}
