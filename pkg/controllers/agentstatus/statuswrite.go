// Package agentstatus writes AgentSession status the way a multi-writer CRD
// requires: each writer (the operator, channelsd) touches ONLY the fields it
// changed, so it never reverts a stale field or clears a field a concurrent
// writer owns. Both entry points send only the caller's diff, and differ in
// what they do about a write that raced another writer:
//
//   - WriteOwned (the operator's mode) favours landing the write. Scalars and
//     queues alone go out as a resourceVersion-free merge patch (an unincluded
//     field is left untouched) that never conflicts. Owned conditions, where a
//     merge patch would replace the co-owned array wholesale, go via a fresh
//     reload + optimistic-locked patch under conflict retry. A write that
//     changes both goes out as one optimistic-locked request, so the two can
//     never land apart — and can therefore fail with a conflict, with nothing
//     persisted. The lock is on the helper's own reload, not on the caller's
//     read: a field in the diff still wins over whatever landed since the
//     caller read.
//   - WriteOwnedLocked (channelsd's approval mode) favours never overwriting.
//     Every write is one patch locked on the resourceVersion the CALLER read,
//     with no retry inside: a conflict is returned, nothing was persisted, and
//     the caller redoes its read-modify-write from a fresh read.
package agentstatus

import (
	"context"
	"fmt"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// WriteOwned persists the changes a writer made to sess since `original` (the
// object as read at the start of its reconcile), touching only the fields it
// changed.
//
//   - Non-condition fields (phase, pending queues, other scalars), when no owned
//     condition changed with them, go through a resourceVersion-free JSON merge
//     patch of just the diff. A field the reconcile did not change is never
//     re-sent, so the operator can't flap phase on a stale read and neither
//     writer reverts the other's scalars; being resourceVersion-free, this
//     patch never conflicts.
//   - Condition changes (for the writer's owned types) go through a fresh reload +
//     Set/Remove + a conditions-only merge patch (optimistic-locked) under
//     RetryOnConflict. Reloading fresh means the co-owned conditions array already
//     holds the other writer's entries; the merge patch replaces that
//     now-complete array without re-serializing any other status field. A full
//     Update was used originally, but it re-serialized the ENTIRE status —
//     including operator-owned fields like effectiveSettings — so a writer whose
//     compiled types lagged the CRD by a required field (e.g.
//     effectiveSettings.reportSessionCost) silently dropped it on the round-trip
//     and the apiserver rejected the whole write. Patching only the conditions
//     diff keeps a condition write robust to that skew.
//   - A write that changes BOTH lands as ONE patch: the non-condition diff rides
//     in the same optimistic-locked request as the conditions, so the two land
//     together or not at all. They used to go out as two requests, and the
//     second could lose every conflict retry after the first had already landed
//     — leaving, for example, a session with no pending interaction but its
//     pending condition still True, which nothing re-derives. This write is NOT
//     resourceVersion-free: it can return a conflict once its retries are
//     spent, and then nothing was persisted — neither half.
//
// owner selects the writer's condition types (operator = non-approval,
// channelsd = approval).
//
// CALLER CONTRACT: `original` must be what THIS writer last persisted (or, for a
// first write, the object as just read) — never an older snapshot it has already
// written past. The non-condition diff is not guarded by the resourceVersion
// the caller read — alone it is resourceVersion-free, and with conditions it is
// locked only on this helper's own reload — so any field present in it wins
// unconditionally; re-sending a field the caller already persisted therefore
// reverts whatever a concurrent writer put there in the meantime, and a list
// field (a merge patch replaces a list wholesale) overwrites whatever a
// concurrent writer added to it. A caller that writes more than once must
// advance its base after each successful write (see
// agentsession.reconcileState). A caller that must not overwrite a concurrent
// change to a field it writes uses WriteOwnedLocked instead.
func WriteOwned(ctx context.Context, c client.Client, sess, original *spiceboxv1alpha1.AgentSession, owner spiceboxv1alpha1.StatusFieldOwner) error {
	return writeOwned(ctx, c, sess, original, owner, false)
}

// WriteOwnedLocked persists the same diff as WriteOwned — only what the writer
// changed between `original` and sess — but as ONE patch locked on the
// resourceVersion of `original`, the object the CALLER read, and with no retry
// of its own.
//
// It exists for a writer whose diff is only correct against the object it was
// computed from. A pending queue is the case: the writer appends to or removes
// from the list it read, and a merge patch replaces the list wholesale, so
// re-sending that list under a newer resourceVersion (what WriteOwned's reload
// does) silently drops an entry another writer added in between — and can
// leave the condition that mirrors the queue saying nothing is pending while
// something is.
//
// Any write to the object since the caller's read — by anyone, to any field —
// therefore comes back as a conflict (apierrors.IsConflict), with nothing
// persisted. The caller must redo its whole read-modify-write from a fresh
// read, recomputing what it writes from what is there now; re-sending the same
// sess against a newer `original` would reintroduce the overwrite.
//
// `original` must carry the resourceVersion it was read at; one that does not
// is refused rather than written unlocked.
func WriteOwnedLocked(ctx context.Context, c client.Client, sess, original *spiceboxv1alpha1.AgentSession, owner spiceboxv1alpha1.StatusFieldOwner) error {
	return writeOwned(ctx, c, sess, original, owner, true)
}

// writeOwned is the one implementation behind WriteOwned and WriteOwnedLocked.
// lockOnCallerRead selects which object the patch is locked on: the caller's
// `original` (one attempt, conflict returned) or a fresh reload (retried here).
func writeOwned(ctx context.Context, c client.Client, sess, original *spiceboxv1alpha1.AgentSession, owner spiceboxv1alpha1.StatusFieldOwner, lockOnCallerRead bool) error {
	// Non-condition fields: merge patch of only the diff. Neutralize conditions in
	// the patch base so they never appear in this patch — they are handled below.
	base := original.DeepCopy()
	base.Status.Conditions = sess.Status.Conditions
	nonConditionChanged := !equality.Semantic.DeepEqual(base.Status, sess.Status)

	set, removed := diffOwnedConditions(original, sess, owner)
	conditionsChanged := len(set) > 0 || len(removed) > 0
	if !conditionsChanged && !nonConditionChanged {
		return nil
	}
	if !conditionsChanged && !lockOnCallerRead {
		if err := c.Status().Patch(ctx, sess.DeepCopy(), client.MergeFrom(base)); err != nil {
			return fmt.Errorf("merge-patch AgentSession status %s/%s: %w", sess.Namespace, sess.Name, err)
		}
		return nil
	}

	// The non-condition diff is a pure function of (original, sess), so compute
	// it once; each attempt below folds it into that attempt's conditions patch.
	var nonConditionPatch []byte
	if nonConditionChanged {
		data, err := client.MergeFrom(base).Data(sess)
		if err != nil {
			return fmt.Errorf("compute AgentSession status diff %s/%s: %w", sess.Namespace, sess.Name, err)
		}
		nonConditionPatch = data
	}

	if lockOnCallerRead {
		// Refused rather than sent: with no resourceVersion the apiserver applies
		// the patch unconditionally, which is exactly the overwrite this mode
		// exists to rule out.
		if original.ResourceVersion == "" {
			return fmt.Errorf("locked AgentSession status write %s/%s: original carries no resourceVersion (it must be the object as read)", sess.Namespace, sess.Name)
		}
		// One attempt, locked on what the caller read. The conflict is returned
		// unwrapped-in-kind (still apierrors.IsConflict) so the caller can tell
		// "redo from a fresh read" from a real failure.
		if err := patchOwned(ctx, c, original, original, nonConditionPatch, set, removed); err != nil {
			return fmt.Errorf("locked AgentSession status write %s/%s: %w", sess.Namespace, sess.Name, err)
		}
		return nil
	}

	// Owned condition changes: fresh reload + conditions-only patch so a co-owned
	// array is never clobbered by a stale snapshot, and no other status field is
	// touched beyond the caller's own diff.
	key := client.ObjectKeyFromObject(sess)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh spiceboxv1alpha1.AgentSession
		if err := c.Get(ctx, key, &fresh); err != nil {
			return fmt.Errorf("reload AgentSession %s/%s for condition write: %w", sess.Namespace, sess.Name, err)
		}
		return patchOwned(ctx, c, &fresh, original, nonConditionPatch, set, removed)
	})
}

// patchOwned sends one optimistic-locked status patch against prior: the owned
// condition changes (set, removed) applied on top of prior's conditions, plus
// the caller's non-condition diff when there is one. prior is what the lock is
// taken on — a fresh reload for WriteOwned, the caller's own read for
// WriteOwnedLocked — and is not modified. original is the caller's read in
// both modes: it is what tells a transition time the writer moved on purpose
// from one meta.SetStatusCondition merely kept (see carryRestampedTransition).
func patchOwned(ctx context.Context, c client.Client, prior, original *spiceboxv1alpha1.AgentSession, nonConditionPatch []byte, set []metav1.Condition, removed []string) error {
	target := prior.DeepCopy()
	for i := range set {
		meta.SetStatusCondition(&target.Status.Conditions, set[i])
		carryRestampedTransition(target.Status.Conditions, original, set[i])
	}
	for _, t := range removed {
		meta.RemoveStatusCondition(&target.Status.Conditions, t)
	}
	// Patch only the conditions diff, carrying prior's resourceVersion
	// (optimistic lock) so a concurrent writer's change 409s. Crucially, the
	// patch body never includes any other status field the caller did not
	// change, so operator-owned fields (effectiveSettings, progress, …) are
	// neither re-serialized nor re-validated against this writer's
	// possibly-stale types.
	conditionPatch := client.MergeFromWithOptions(prior, client.MergeFromWithOptimisticLock{})
	if nonConditionPatch == nil {
		return c.Status().Patch(ctx, target, conditionPatch)
	}
	conditionData, err := conditionPatch.Data(target)
	if err != nil {
		return fmt.Errorf("compute AgentSession conditions diff %s/%s: %w", prior.Namespace, prior.Name, err)
	}
	// The two diffs touch disjoint fields (conditions were neutralized out of
	// the non-condition one), so composing them is a plain union.
	combined, err := jsonpatch.MergeMergePatches(nonConditionPatch, conditionData)
	if err != nil {
		return fmt.Errorf("combine AgentSession status patches %s/%s: %w", prior.Namespace, prior.Name, err)
	}
	return c.Status().Patch(ctx, target, client.RawPatch(types.MergePatchType, combined))
}

// carryRestampedTransition persists a transition time the writer moved on
// purpose. meta.SetStatusCondition keeps the stored LastTransitionTime
// whenever the status is unchanged, and a writer that builds its conditions
// through it never moves the time on such a change — so a time later than the
// one in original, on an unchanged status, is a deliberate re-stamp (a
// session arriving in line again: Admitted False/Reclaimed → False/Queued at
// now) and is copied onto the stored condition.
func carryRestampedTransition(stored []metav1.Condition, original *spiceboxv1alpha1.AgentSession, cur metav1.Condition) {
	old := meta.FindStatusCondition(original.Status.Conditions, cur.Type)
	if old == nil || old.Status != cur.Status || !cur.LastTransitionTime.After(old.LastTransitionTime.Time) {
		return
	}
	if c := meta.FindStatusCondition(stored, cur.Type); c != nil && c.Status == cur.Status {
		c.LastTransitionTime = cur.LastTransitionTime
	}
}

// diffOwnedConditions returns the owner's conditions that were added or changed
// (set) and those removed, between original and sess.
func diffOwnedConditions(original, sess *spiceboxv1alpha1.AgentSession, owner spiceboxv1alpha1.StatusFieldOwner) (set []metav1.Condition, removed []string) {
	owns := func(t string) bool {
		return spiceboxv1alpha1.IsApprovalCondition(t) == (owner == spiceboxv1alpha1.OwnerApprovals)
	}
	for i := range sess.Status.Conditions {
		cur := sess.Status.Conditions[i]
		if !owns(cur.Type) {
			continue
		}
		old := meta.FindStatusCondition(original.Status.Conditions, cur.Type)
		if old == nil || old.Status != cur.Status || old.Reason != cur.Reason ||
			old.Message != cur.Message || old.ObservedGeneration != cur.ObservedGeneration {
			set = append(set, cur)
		}
	}
	for i := range original.Status.Conditions {
		old := original.Status.Conditions[i]
		if owns(old.Type) && meta.FindStatusCondition(sess.Status.Conditions, old.Type) == nil {
			removed = append(removed, old.Type)
		}
	}
	return set, removed
}
