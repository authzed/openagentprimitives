package pipeline

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkey"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// asidesHeader frames the turn catchUpAsides seeds. It is an instruction to the
// model and nothing more: it asks for these messages to be treated as
// background, and nothing downstream enforces that they are.
const asidesHeader = "Messages in this thread that people addressed to each other, not to you. " +
	"Do not reply to them or act on them. Use them only if the current message, or a later one, asks about them."

// mentionOnly reports whether sess routes only messages that mention the agent
// (an adopted thread). Such a session's other messages reach it through
// catchUp, asides included.
func mentionOnly(sess *spiceboxv1alpha1.AgentSession) bool {
	return sess.Spec.InputChannel != nil && sess.Spec.InputChannel.RoutingMode == "mention_only"
}

// noteAside handles an inbound the listener flagged as an aside
// (channelkinds.InboundEvent.Aside): a message in the conversation that was
// addressed to someone other than the agent.
//
// It starts no turn. Nothing is appended to memory, nothing is published to the
// session, no session is created, forked or continued, no permission is checked
// or requested, and neither the pre-turn annotations nor the requester stamp is
// written — the author did not speak to the agent, and must not become the
// subject its later tool calls are authorized as.
//
// All it does is record, on the session that owns the conversation, the cursor
// of the earliest aside not yet seeded (AnnotationAsidesSinceTS), so the next
// message that IS addressed to the agent knows to fetch them (catchUpAsides).
// The aside's own text is not stored anywhere here; it is read back from the
// channel when it is wanted.
//
// With no session a runner will still serve — none, a finished one, a held one
// — the aside is ignored: there is no later turn in that session for it to be
// background to. A mention_only session is ignored too, because its catch-up
// already seeds every message it was not sent, and noting the aside as well
// would seed it twice.
//
// The session is the one the conversation correlates to. An inbound redirect
// that applies only to a human's turn (the attended-child one) is not followed:
// the asides belong to the thread, and the marker waits on the thread's own
// session.
func (p *Pipeline) noteAside(ctx context.Context, ev channelkinds.InboundEvent) (channelkinds.InboundDecision, error) {
	logger := log.FromContext(ctx)
	ignored := channelkinds.InboundDecision{Outcome: channelkinds.OutcomeAside}

	ts := ev.External["message_ts"]
	if ts == "" {
		// Nothing to name the aside by, so nothing can be read back later.
		logger.Info("aside carries no message cursor; it will not be available to the agent as background",
			"channel", channelRefForLog(ev.Channel), "channelKey", ev.ChannelKey)
		return ignored, nil
	}

	sessions, err := p.correlateSessions(ctx, ev, channelkey.LabelValue(ev.ChannelKey))
	if err != nil {
		return channelkinds.InboundDecision{Outcome: channelkinds.OutcomeInternalError}, err
	}
	active, _, _ := p.classifyCorrelated(ctx, &sessions)
	if active == nil {
		logger.V(1).Info("aside ignored: no active session for this conversation",
			"channel", channelRefForLog(ev.Channel), "channelKey", ev.ChannelKey)
		return ignored, nil
	}
	sessRef := active.Namespace + "/" + active.Name
	if mentionOnly(active) {
		logger.V(1).Info("aside ignored: a mention-only session's catch-up already carries it",
			"session", sessRef)
		return ignored, nil
	}

	// Only the text of an aside is ever carried — it is read back from the
	// channel's history, which has no attachment bytes to offer.
	if n := len(ev.Attachments); n > 0 {
		logger.V(1).Info("aside attachments not carried: only its text can reach the agent as background",
			"session", sessRef, "channel", channelRefForLog(ev.Channel), "attachments", n)
	}

	noted := channelkinds.InboundDecision{
		Outcome: channelkinds.OutcomeAside,
		Session: channelkinds.SessionInfo{Namespace: active.Namespace, Name: active.Name, Channel: active.Spec.InputChannel},
	}
	if err := p.markAsidesSince(ctx, client.ObjectKeyFromObject(active), ts); err != nil {
		// Not returned: there is no turn to fail and nobody waiting on one.
		// What is lost is this message as background for a later turn, unless
		// another aside lands and marks the session after all.
		logger.Info("aside not noted: marking the session failed, so this message is lost as background for the agent's later turns",
			"session", sessRef, "ts", ts, "err", err.Error())
		return noted, nil
	}
	logger.V(1).Info("aside noted; no turn started", "session", sessRef, "ts", ts)
	return noted, nil
}

// markAsidesSince records ts as the session's earliest unseeded aside, unless
// an earlier one is already recorded.
//
// Set once, and the smaller cursor wins: two asides arriving together each read
// the session before either has written, so a plain merge patch would let the
// later one overwrite the earlier and the earlier would never be fetched. The
// write is therefore made against a fresh read under an optimistic lock and
// retried on conflict, where the retry sees the other writer's cursor and keeps
// whichever is smaller. Cursors are compared as strings, the same ordering
// catchUp relies on for AnnotationBackfilledThroughTS.
func (p *Pipeline) markAsidesSince(ctx context.Context, key types.NamespacedName, ts string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur spiceboxv1alpha1.AgentSession
		if err := p.K8s.Get(ctx, key, &cur); err != nil {
			return err
		}
		if since := cur.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS]; since != "" && since <= ts {
			return nil
		}
		base := cur.DeepCopy()
		if cur.Annotations == nil {
			cur.Annotations = map[string]string{}
		}
		cur.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS] = ts
		return p.K8s.Patch(ctx, &cur, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// clearAsidesSince removes the marker once the asides from seededFrom onward
// have been seeded — but only if it still reads seededFrom. A different value
// means an aside older than the window just read was noted while this turn was
// being prepared; it was not seeded, and its marker must survive for the next
// turn.
func (p *Pipeline) clearAsidesSince(ctx context.Context, key types.NamespacedName, seededFrom string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur spiceboxv1alpha1.AgentSession
		if err := p.K8s.Get(ctx, key, &cur); err != nil {
			return err
		}
		if cur.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS] != seededFrom {
			return nil
		}
		base := cur.DeepCopy()
		delete(cur.Annotations, spiceboxv1alpha1.AnnotationAsidesSinceTS)
		return p.K8s.Patch(ctx, &cur, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// catchUpAsides seeds the asides a default-routing session was never handed —
// the messages people in its thread addressed to each other — as one background
// turn, ahead of the live message that is about to be appended. It runs only
// when noteAside has marked the session, so a thread with no asides costs no
// history read.
//
// It is NOT catchUp, and must not become it. A mention_only session missed
// everything since its cursor; a default-routing one was sent every reply
// except the asides, so seeding the whole window would hand it most of the
// thread a second time. Which messages are asides is the kind's answer
// (HistoryMessage.Aside), made by the same rule its listener used to withhold
// them — this function reads no transport markup.
//
// The window runs from the marker, INCLUSIVE — the marker names the first
// aside itself — up to but not including the triggering message, which is
// appended by the caller. The agent's own messages are skipped as in catchUp.
//
// Like catchUp it grants NO interact and checks none: these are the words of
// people who may hold no standing on the session, seeded into its transcript as
// plain text with no author attribution, and seeding them makes none of those
// people a participant. Only text is carried; an aside's attachments are not.
//
// Best-effort throughout, and biased toward seeding twice rather than never:
//   - a failed history read leaves the marker set, so the next message retries;
//   - so does a failed append;
//   - the marker is cleared only AFTER the append succeeds, so a crash (or a
//     failed clear) between the two re-seeds the same asides once more on the
//     next message. Duplicate background is the accepted direction — losing it
//     is silent, and nobody would know to ask.
//
// One window stays open: an aside written after the triggering message but
// noted before the clear lands finds the marker already present, leaves it, and
// is then cleared with it. That one aside is lost as background — the next
// aside marks the session at its own, later cursor, and the read that follows
// starts there. Closing it would take a write on every aside rather than on the
// first, to buy back a message posted within the moment a turn was starting.
func (p *Pipeline) catchUpAsides(
	ctx context.Context,
	sess *spiceboxv1alpha1.AgentSession,
	ev channelkinds.InboundEvent,
) {
	logger := log.FromContext(ctx)
	sessRef := sess.Namespace + "/" + sess.Name
	since := sess.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS]
	triggerTS := ev.External["message_ts"]
	if triggerTS == "" {
		// Not a message from the conversation's own history (a session-view
		// inbound, say), so there is no position to read up to. The marker
		// waits for one that has it.
		logger.V(1).Info("aside catch-up deferred: this inbound carries no message cursor", "session", sessRef)
		return
	}

	page, err := p.ReadHistory(ctx, ev.Channel, ev.ChannelKey, channelkinds.ReadHistoryOpts{
		AfterTS:   since,
		BeforeTS:  triggerTS,
		Inclusive: true,
	})
	if err != nil {
		logger.Info("aside catch-up: ReadHistory failed; proceeding with the live message only and retrying on the next one",
			"session", sessRef, "err", err.Error())
		return
	}

	asides := make([]channelkinds.HistoryMessage, 0, len(page.Messages))
	for _, m := range page.Messages {
		// Bounds are re-applied here rather than trusted to the reader: an
		// inclusive read returns the triggering message, and a thread reader
		// may return the thread's root whatever the lower bound says.
		if !m.Aside || m.FromSelf || m.TS < since || m.TS >= triggerTS {
			continue
		}
		asides = append(asides, m)
	}
	if len(asides) > 0 {
		if aerr := p.Memory.Append(ctx, sess.Namespace, sess.Name, MemTurn{
			Role:    "user",
			Content: []MemContent{{Type: "text", Text: formatTranscript(asidesHeader, asides, false)}},
		}); aerr != nil {
			logger.Info("aside catch-up: append failed; proceeding with the live message only and retrying on the next one",
				"session", sessRef, "err", aerr.Error())
			return
		}
	}

	// Cleared even when nothing was seeded: the asides the marker stood for
	// are gone from the channel (deleted, or edited into something else), and
	// leaving it would re-read the thread on every message for nothing.
	if cerr := p.clearAsidesSince(ctx, client.ObjectKeyFromObject(sess), since); cerr != nil {
		logger.Info("aside catch-up: failed to clear the marker; the same messages will be seeded again on the next one",
			"session", sessRef, "err", cerr.Error())
	}
}
