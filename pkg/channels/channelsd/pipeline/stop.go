// pkg/channels/channelsd/pipeline/stop.go
//
// Stop phrases: a person who may talk to a session sends one of the class's
// stop phrases (spec.stop; "stop" and the stop-sign emoji by default) as the
// whole message, and the agent stops the work in progress. The message is
// still recorded in the transcript like any other, so the agent reads it on
// the next turn; what differs is that channelsd also asks the runner to stop,
// and does not raise the "your message is queued" card for it.
package pipeline

import (
	"context"
	"strings"
	"unicode"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	chregistry "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/registry"
	"github.com/authzed/openagentprimitives/pkg/channels/notice"
)

// maxStopMessageLen bounds the messages worth comparing at all, so an ordinary
// message never costs a class read. Phrases are capped at 64 by the CRD; the
// headroom is for a leading mention and punctuation.
const maxStopMessageLen = 160

// isStopMessage reports whether text, as a whole, is one of phrases. Matching
// ignores case, surrounding whitespace and punctuation, and a leading mention
// of the agent itself, so "Stop!" and "@agent stop" match "stop" while "stop
// the deploy" does not: an instruction that merely starts with the word is a
// request for the agent, not a stop.
func isStopMessage(text string, phrases []string, selfMention string) bool {
	norm := normalizeStopText(text, selfMention)
	if norm == "" {
		return false
	}
	for _, p := range phrases {
		if n := normalizeStopText(p, ""); n != "" && strings.EqualFold(norm, n) {
			return true
		}
	}
	return false
}

func normalizeStopText(s, selfMention string) string {
	s = strings.TrimSpace(s)
	if selfMention != "" {
		s = strings.TrimSpace(strings.TrimPrefix(s, selfMention))
	}
	// Trim punctuation, not symbols: the stop-sign emoji is a symbol and must
	// survive, and so must the colons of a ":octagonal_sign:" shortcode.
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != ':')
	})
}

// stopReach is what a stop phrase can do for a session in its current phase.
type stopReach int

const (
	// stopNothingRunning: no runner, nothing in progress to stop.
	stopNothingRunning stopReach = iota
	// stopLive: a runner is subscribed and working or blocked on an approval.
	stopLive
	// stopNotYetListening: a runner is starting and has not subscribed, so a
	// stop request would be lost. The phrase is delivered as an ordinary
	// message instead, which the agent reads as its latest instruction.
	stopNotYetListening
)

func stopReachFor(sess *spiceboxv1alpha1.AgentSession) stopReach {
	switch sess.Status.Phase {
	case spiceboxv1alpha1.AgentSessionPhaseRunning, spiceboxv1alpha1.AgentSessionPhaseAwaitingDecision:
		return stopLive
	case spiceboxv1alpha1.AgentSessionPhasePending:
		return stopNotYetListening
	}
	return stopNothingRunning
}

// isStopFor reports whether ev is a stop phrase for active's class. Only a
// person can stop a session; another agent's message is never one. A class
// that cannot be read is logged and treated as no stop, so the message is
// delivered as the ordinary message it would otherwise be.
func (p *Pipeline) isStopFor(ctx context.Context, active *spiceboxv1alpha1.AgentSession, ev channelkinds.InboundEvent, nonHumanSubject bool) bool {
	if nonHumanSubject || ev.FromAgent || len(ev.MessageText) > maxStopMessageLen || strings.TrimSpace(ev.MessageText) == "" {
		return false
	}
	if p.K8s == nil {
		log.FromContext(ctx).Info("stop phrases: no cluster client wired; delivering the message as ordinary input",
			"session", active.Namespace+"/"+active.Name)
		return false
	}
	var class spiceboxv1alpha1.AgentClass
	if err := p.K8s.Get(ctx, client.ObjectKey{Namespace: active.Namespace, Name: active.Spec.Class}, &class); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("stop phrases: could not read the agent class; delivering the message as ordinary input",
				"session", active.Namespace+"/"+active.Name, "class", active.Spec.Class, "err", err.Error())
		}
		return false
	}
	return isStopMessage(ev.MessageText, class.Spec.EffectiveStopPhrases(), selfMentionFor(ev))
}

// selfMentionFor is the agent's own mention token on ev's channel, or "" when
// the kind has none.
func selfMentionFor(ev channelkinds.InboundEvent) string {
	if ev.Channel == nil {
		return ""
	}
	k, ok := chregistry.Get(ev.Channel.Spec.Kind)
	if !ok {
		return ""
	}
	sm, ok := k.(channelkinds.SelfMentioner)
	if !ok {
		return ""
	}
	return sm.SelfMention(ev.External)
}

// publishStop asks active's runner to stop. Best-effort with a log: the stop
// phrase is already in the transcript, so a runner that never hears the
// request still reads it on its next turn.
func (p *Pipeline) publishStop(ctx context.Context, active *spiceboxv1alpha1.AgentSession, ev channelkinds.InboundEvent) {
	pl := channelevents.StopRequestPayload{
		RequestID:        mintRequestID(),
		SessionRef:       active.Namespace + "/" + active.Name,
		Requester:        toEnvelopeIdentity(ev.ExternalIDs),
		RequesterMention: ev.SenderMention,
	}
	if err := channelevents.PublishIn(p.NATS.Publish, active.Namespace, active.Name, channelevents.KindStopRequest, pl); err != nil {
		log.FromContext(ctx).Info("stop phrase: publishing the stop request failed; the agent will read the message on its next turn instead",
			"session", pl.SessionRef, "requestID", pl.RequestID, "err", err.Error())
	}
}

// nothingToStopNotice answers a stop phrase sent while nothing is running, so
// the person sees it landed rather than silence.
func nothingToStopNotice() *notice.Notice {
	return notice.New(categories.NothingToStop, notice.Args{
		Lead:     "Nothing to stop",
		Body:     "The agent isn't working on anything right now.",
		Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceRequester},
	})
}
