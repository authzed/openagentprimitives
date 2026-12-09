package outbound

import (
	"encoding/json"

	"github.com/nats-io/nats.go"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
)

// humanDirectedKinds is the set of envelope kinds whose reader must be a
// PERSON: each one asks for, records, or refuses a decision that only a human
// has the standing to make. The relay resolves these through the lineage to a
// channel a human actually reads (see handle), instead of through the
// session's own binding.
//
// An EXPLICIT list, never a default branch. The two buckets are "a person
// decides this" and "an agent may read this", and nothing about a new envelope
// kind's Go type says which it is. A default would silently sort the next
// sub-channel someone adds into whichever bucket the switch happened to fall
// through to, which is the same defect this map exists to fix — so a new kind
// is added here by someone who thought about the question, or it routes
// conversationally.
//
// The membership today is the interaction family, and it is the whole
// escalation surface: since the interaction rewrite, every prompt category —
// tool approval, credential request, identity choice, plan gate, session-hold
// release — rides KindInteractionRequest with a channelinteractions.Category
// discriminator, rather than a kind of its own.
//
//   - KindInteractionRequest is the card itself.
//   - KindInteractionApplied is its resolution, rendered in place of the card
//     to the same audience. Delivering it anywhere but where the card went
//     leaves a resolved prompt showing its buttons forever.
//   - KindInteractionDecisionRejected goes back to a person who clicked and
//     lacked standing. Its whole content is "you may not decide this", which
//     is meaningless to any reader but the human who clicked.
//
// Deliberately NOT here: the view/UI offers (live_view_offer,
// session_view_offer, agent_ui_offer), thread_title, user_echo, and the
// queued_messages pair. Each is human-facing in intent, but each is routed
// through SubChannelSenderFor, and the `agent` kind returns nil for every
// sub-channel name — so those already fail closed on a conversational child
// (dropped and logged, never delivered to a session's context). Moving them
// here would not close a hole; it would change where a headless child's
// offers land, which is a delivery feature and not this guard's business.
var humanDirectedKinds = map[channelevents.Kind]struct{}{
	channelevents.KindInteractionRequest:          {},
	channelevents.KindInteractionApplied:          {},
	channelevents.KindInteractionDecisionRejected: {},
}

// isHumanDirected reports whether env.Kind is one the relay must route to a
// human-readable channel.
func isHumanDirected(k channelevents.Kind) bool {
	_, ok := humanDirectedKinds[k]
	return ok
}

// sheddableKinds is the set of envelope kinds a full session backlog gives up
// first (see backlogClass): progress that a later envelope of the same kind,
// or the reply itself, supersedes.
//
// An EXPLICIT list for the reason humanDirectedKinds is one: nothing about a
// new kind's Go type says whether losing one is harmless, and a default would
// decide it by accident. A kind not listed here is not shed.
//
// Being listed is necessary, not sufficient. Two of these kinds also carry an
// event that ENDS what the others were progress towards, and nothing later
// repeats an ending — see backlogClassOf, which reads the payload to tell
// them apart.
//
//   - KindAssistantStreamDelta's text_delta is the live rendering of a reply
//     whose full text arrives in the user_message that finalises it. It is
//     published per token, so it is also what fills a lane. Only text_delta
//     is shed.
//   - KindToolActivity is a watchdog tick; the next one re-arms the same timer.
//   - KindTurnProgress and KindOperationActivity are throttled SNAPSHOTS of
//     cumulative state, each replacing the last. An operation_activity marked
//     Cleared is the last of its run and is not shed.
//
// Deliberately NOT here: tool_progress (its Done=true removes a tool from the
// status line, and nothing later repeats it), turn_activity (an active⇄paused
// transition the silence watchdog cannot infer), and the tool_session stream
// (output, not progress — a gap corrupts it).
var sheddableKinds = map[channelevents.Kind]struct{}{
	channelevents.KindAssistantStreamDelta: {},
	channelevents.KindToolActivity:         {},
	channelevents.KindTurnProgress:         {},
	channelevents.KindOperationActivity:    {},
}

// backlogClassOf is how a full session backlog treats msg. It reads the kind
// from the SUBJECT because the decision is made in the NATS callback, before
// any envelope is decoded. The subject's kind is the publisher's word, but
// only about its own session's lane: mislabelling an envelope can cost or
// spare that session's own output, nobody else's.
func backlogClassOf(msg *nats.Msg) backlogClass {
	_, _, kind, ok := channelevents.ParseOutSubjectKind(msg.Subject)
	switch {
	case !ok:
		return backlogOrdinary
	case kind == channelevents.KindUserMessage || isHumanDirected(kind):
		// What a person is waiting on: the agent's reply, and the interaction
		// family — a card, its resolution, a refused click.
		return backlogProtected
	}
	if _, shed := sheddableKinds[kind]; !shed {
		return backlogOrdinary
	}
	switch kind {
	case channelevents.KindAssistantStreamDelta, channelevents.KindOperationActivity:
		return progressClassOf(kind, msg.Data)
	default:
		return backlogSheddable
	}
}

// progressClassOf separates the progress in a sheddable kind from the event
// that ends it, for the two kinds that carry both. It decodes only the two
// payload fields that say which, since it runs per token in the NATS
// callback. A payload that does not decode is not shed: nothing here can say
// it is harmless to lose, and handle logs it when its turn comes.
func progressClassOf(kind channelevents.Kind, data []byte) backlogClass {
	var peek struct {
		Payload struct {
			EventType string `json:"eventType"`
			Cleared   bool   `json:"cleared"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &peek); err != nil {
		return backlogOrdinary
	}
	if kind == channelevents.KindOperationActivity {
		// Cleared tears the operation tree down and reverts the status line.
		// Shed, the surface shows a finished operation as running until the
		// next one starts.
		if peek.Payload.Cleared {
			return backlogOrdinary
		}
		return backlogSheddable
	}
	switch peek.Payload.EventType {
	case "text_delta":
		return backlogSheddable
	case "stop":
		// Protected, not merely unshed, because the reply depends on it: a
		// kind that streams into a message it later edits finalises that
		// message on stop, and the user_message that follows is placed by
		// whether that happened. Lose the stop and the protected reply lands
		// in the wrong place, with the next turn streaming into this one's
		// leftover. It is published once per model call, never per token, so
		// it cannot be what spends the reserve.
		return backlogProtected
	default:
		// tool_use_start / tool_use_stop, and any event type added later:
		// markers, not superseded text.
		return backlogOrdinary
	}
}
