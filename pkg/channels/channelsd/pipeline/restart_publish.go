package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/agent/restartmarker"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
)

// NewRestartPublisher returns a RestartSubmitFunc that:
//  1. Resolves the trigger user's canonical subject.
//  2. Computes a deterministic child session name.
//  3. Patches AgentSession.Status.PendingRestart so the operator's
//     reconciler picks up the restart on its next watch event.
//  4. Publishes a KindRestartTrigger envelope on NATS for
//     observability. Best-effort — a publish failure is logged but
//     doesn't block the reconciler since the CR-status patch is the
//     authoritative trigger.
//
// signer attests the marker in step 3. The operator refuses an unsigned marker
// (the session's own runner can write that field too — see pkg/agent/restartmarker),
// so a nil signer is an error rather than an unsigned write.
func NewRestartPublisher(publish channelevents.PublishFunc, k8s client.Client, signer *restartmarker.Signer) channelkinds.RestartSubmitFunc {
	return func(ctx context.Context, t channelkinds.RestartTrigger) error {
		// The forker must resolve to a real user — the SessionFork gate keys
		// agentsession#fork on the owner's user:<email>. A dropped email would
		// mint a synthetic subject that fails the owner-check and denies the
		// owner the right to restart their own session; surface it as an error
		// instead of silently minting the phantom subject.
		canonical, err := identity.FromExternal(
			identity.Kind(t.TriggeredBy.Kind),
			identity.TeamScope(t.TriggeredBy.TeamScope),
			identity.RawExternalID(t.TriggeredBy.ExternalID),
			identity.Email(t.TriggeredBy.Email),
		).Subject()
		if err != nil {
			return fmt.Errorf("NewRestartPublisher: forker identity unresolved (no verified email): %w", err)
		}
		target := deterministicForkName(t.SessionRef.Name, int(t.CutTurnIndex), t.NewUserText)
		payload := channelevents.RestartTriggerPayload{
			CutTurnIndex:      t.CutTurnIndex,
			NewUserText:       t.NewUserText,
			TriggeredBy:       canonical,
			TargetSessionName: target,
			KindRequestRef:    t.KindRequestRef,
		}
		if verr := payload.Validate(); verr != nil {
			return fmt.Errorf("NewRestartPublisher: validate: %w", verr)
		}

		// 1. Patch AgentSession.Status.PendingRestart — the authoritative
		//    trigger for the operator's restart reconciler.
		if signer == nil {
			return fmt.Errorf("NewRestartPublisher: no restart-marker signer configured; refusing to write a marker the operator will reject")
		}
		// Redone from a fresh read when the write collides with another writer
		// (updateApprovalStatus): the user asked for this restart and nothing
		// re-submits it. The marker is signed inside, against the session as read
		// for that attempt.
		requestedAt := metav1.Now()
		key := types.NamespacedName{Namespace: t.SessionRef.Namespace, Name: t.SessionRef.Name}
		if _, err := updateApprovalStatus(ctx, k8s, key, func(cur *spiceboxv1alpha1.AgentSession) error {
			cur.Status.PendingRestart = &spiceboxv1alpha1.PendingRestart{
				CutTurnIndex:      t.CutTurnIndex,
				NewUserText:       t.NewUserText,
				TriggeredBy:       canonical,
				RequestedAt:       requestedAt,
				TargetSessionName: target,
			}
			if err := signer.Sign(cur, cur.Status.PendingRestart); err != nil {
				return fmt.Errorf("sign marker: %w", err)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("NewRestartPublisher: apply agentsession approval status: %w", err)
		}

		// 2. NATS envelope (best-effort, observability only).
		if err := channelevents.PublishIn(publish, t.SessionRef.Namespace, t.SessionRef.Name,
			channelevents.KindRestartTrigger, payload); err != nil {
			log.FromContext(ctx).Info("NewRestartPublisher: NATS publish failed (best-effort)",
				"session", t.SessionRef.Namespace+"/"+t.SessionRef.Name, "err", err.Error())
		}
		return nil
	}
}

// forkSuffixLen is the length of the suffix every fork, continuation and
// takeover name appends to its parent's: "-fk", "-ic" or "-tk" plus 6 hex.
const forkSuffixLen = 9

// maxParentLen is how many bytes of the parent session's name a child's name
// may carry before that suffix. A new session's name is capped at 54
// (AgentSessionNameMaxLength: it is stamped as a label value on everything the
// session owns, and leaves room for its workspace Job prefixes), so the
// parent's share is 45. A parent named before the cap was lowered may be
// longer than 54 itself; it is shortened here like any other.
//
// It used to be 244, sized for the 253 an object NAME allows. That let a child
// be created and then never run: each generation adds 9 bytes, so a
// channel-minted name (up to 49) was past 63 by its second restart, and the
// child's pods were refused for carrying its name as a label.
const maxParentLen = spiceboxv1alpha1.AgentSessionNameMaxLength - forkSuffixLen

// forkParentPart is the part of parent a child's name carries: all of it when
// it leaves room for the suffix, and otherwise a readable prefix plus a hash
// of the WHOLE parent name. The hash is what a plain cut lacked: two parents
// sharing their first 45 bytes, restarted with the same text, would otherwise
// be given the same child. A parent that fits is untouched. The child's
// spec.forkedFrom carries the parent's name in full either way.
func forkParentPart(parent string) string {
	return boundedname.Shorten(parent, maxParentLen)
}

// deterministicForkName computes the child session name. Schema:
//
//	<parent>-fk<6-hex-of-sha256(cutTurn || newText)>
//
// parent+hash makes the name idempotent for the same
// (parent, cut, edit) tuple — a duplicate trigger from two channelsd
// replicas yields the same name, so the controller's Create returns
// AlreadyExists harmlessly.
//
// A parent longer than maxParentLen is shortened first (forkParentPart) so
// the resulting name never exceeds AgentSessionNameMaxLength.
func deterministicForkName(parent string, cutTurn int, newText string) string {
	parent = forkParentPart(parent)
	h := sha256.New()
	fmt.Fprintf(h, "%d|", cutTurn)
	h.Write([]byte(newText))
	sum := h.Sum(nil)
	return fmt.Sprintf("%s-fk%s", parent, hex.EncodeToString(sum[:3])) // 6 hex chars
}

// deterministicInheritName computes the child session name for a
// continuation-inherit fork. Schema:
//
//	<parent>-ic<6-hex-of-sha256(newText)>
//
// The "-ic" suffix (inherit-continuation) keeps it from colliding with the
// parent or with a restart child ("-fk"). Deterministic on (parent, newText)
// so a duplicate inbound from two channelsd replicas yields the same name —
// the reconciler's Create then returns AlreadyExists harmlessly. There is no
// cut turn in inherit mode (the whole transcript carries), so newText is the
// only hashed input.
func deterministicInheritName(parent, newText string) string {
	parent = forkParentPart(parent)
	h := sha256.New()
	h.Write([]byte(newText))
	sum := h.Sum(nil)
	return fmt.Sprintf("%s-ic%s", parent, hex.EncodeToString(sum[:3])) // 6 hex chars
}

// deterministicTakeoverName computes the child session name for a different-user
// takeover fork. Schema:
//
//	<parent>-tk<6-hex-of-sha256(ownerCanonical\x00newText)>
//
// The "-tk" suffix (takeover) keeps it distinct from the parent, a restart
// child ("-fk"), and an inherit child ("-ic"). The new owner is hashed in
// alongside the text so two DIFFERENT users taking the same terminal thread
// over yield DIFFERENT child names (they must not collide). Deterministic on
// (parent, owner, newText) so a duplicate inbound from two channelsd replicas
// yields the same name — Create then returns AlreadyExists harmlessly.
func deterministicTakeoverName(parent, ownerCanonical, newText string) string {
	parent = forkParentPart(parent)
	h := sha256.New()
	h.Write([]byte(ownerCanonical))
	h.Write([]byte{0})
	h.Write([]byte(newText))
	sum := h.Sum(nil)
	return fmt.Sprintf("%s-tk%s", parent, hex.EncodeToString(sum[:3])) // 6 hex chars
}
