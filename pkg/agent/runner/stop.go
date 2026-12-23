package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/guardian/approval"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/notice"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/lifecycle"
)

// StopRequest is one person's request, made by sending a stop phrase, to stop
// the work this session has in progress. Who it names is for the notice the
// channel shows; channelsd has already checked that they may interact with
// the session.
type StopRequest struct {
	RequestID string
	// RequesterMention is the channel's token for mentioning the requester,
	// empty on a kind without one.
	RequesterMention string
}

// stoppedTurnText is recorded as the agent's own turn when it stops. Two jobs:
// the model reads it on the next message and knows why its last piece of work
// is unfinished, and a runner resumed before that message finds the
// transcript ending with the agent's turn, which parks it instead of answering
// a "stop" nobody asked it to answer.
const stoppedTurnText = "I stopped what I was doing because someone in the conversation asked me to. " +
	"I'm waiting for their next message before doing anything else."

// Stop ends the round in progress at the next point it safely can. Unlike
// Interrupt it never refuses: the model call and every tool that changes no
// durable state are cancelled now, pending approvals are declined, and a tool
// that does change state is left to finish, because cutting it off halfway
// leaves state nobody recorded. The loop notices the request at its next
// boundary (stopRound) and goes idle without calling the model again.
//
// The request is recorded before anything is cancelled, so a dispatch that a
// declined approval or a cancelled tool unblocks already sees it.
func (l *Loop) Stop(ctx context.Context, req StopRequest) {
	l.interrupts.requestStop(req)
	if l.Approval != nil {
		for _, reqID := range l.Approval.PendingRequestIDsForSession(l.sessionRef()) {
			l.Approval.DeliverDecision(reqID, approval.Decision{Approved: false, Reason: "stopped by user"})
		}
	}
	cancelInterruptibleTools(ctx, l.interrupts.currentTools(), l.sessionRef())
}

// requestStop records req (the first stop wins until it is taken) and cancels
// the provider call and every interruptible in-flight tool. Stateful tools are
// skipped, exactly as fire skips them.
func (r *interruptRegistry) requestStop(req StopRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stop == nil {
		r.stop = &req
	}
	for _, c := range r.stopWaiters {
		c(errStoppedByUser)
	}
	for _, e := range r.cancels {
		if isInterruptibleTool(e.tool) {
			e.cancel(errInterruptedByUser)
		}
	}
	if r.providerCancel != nil {
		r.providerCancel(errInterruptedByUser)
	}
}

// errStoppedByUser is the cause on an approval wait a stop ended.
var errStoppedByUser = errors.New("stopped by user")

// stopAware returns a context derived from parent that is cancelled when a
// stop is requested, or already cancelled if one is pending. Approval waits
// use it, because Stop can only decline the approvals that are pending when it
// runs: one that registers a moment later would otherwise wait out its whole
// deadline for a click nobody will make. release deregisters it.
func (r *interruptRegistry) stopAware(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stop != nil {
		cancel(errStoppedByUser)
		return ctx, func() { cancel(nil) }
	}
	if r.stopWaiters == nil {
		r.stopWaiters = map[int]context.CancelCauseFunc{}
	}
	id := r.nextStopWaiter
	r.nextStopWaiter++
	r.stopWaiters[id] = cancel
	return ctx, func() {
		r.mu.Lock()
		delete(r.stopWaiters, id)
		r.mu.Unlock()
		cancel(nil)
	}
}

// takeStop returns the pending stop request, if any, clearing it. It also
// clears a pending interrupt: a stop supersedes jumping the queue.
func (r *interruptRegistry) takeStop() (StopRequest, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stop == nil {
		return StopRequest{}, false
	}
	req := *r.stop
	r.stop = nil
	r.requested = false
	return req, true
}

// drainForStop places the queued messages, the stop phrase among them, ahead
// of the stopped turn. channelsd writes the phrase before it asks for the stop,
// so an empty read means that write is not visible yet, not that there is
// nothing to place: it re-reads on drainAwaitResume's schedule. Without the
// retry the stopped turn lands first, and the phrase, found later, wakes the
// session and is answered by the model. Placed silently: the stop notice is
// the announcement. Still empty after the bound, it gives up; the phrase may
// already have been placed by an earlier drain.
func (l *Loop) drainForStop(ctx context.Context, nextIndex int) (int, error) {
	placed, next, err := l.drainInbox(ctx, nextIndex)
	for attempt := 1; err == nil && len(placed) == 0 && attempt <= awaitResumeDrainRetries; attempt++ {
		select {
		case <-ctx.Done():
			return next, ctx.Err()
		case <-time.After(awaitResumeDrainRetryBackoff):
		}
		placed, next, err = l.drainInbox(ctx, nextIndex)
	}
	return next, err
}

// stopRound ends the round for a stop request. Queued messages, the stop
// phrase among them, are placed into the transcript without being answered,
// the agent's stopped turn is recorded after them, the channel is told who
// stopped it, and the session parks Idle until the next message.
func (l *Loop) stopRound(ctx context.Context, nextIndex int, req StopRequest) error {
	session := l.SessionKey.Namespace + "/" + l.SessionKey.Name
	next, err := l.drainForStop(ctx, nextIndex)
	if err != nil {
		// What was placed is durable; anything left stays queued, and
		// idleWithWakeRecheck below wakes the session to answer it.
		slog.Default().Info("stop: placing queued messages failed; the rest stay queued",
			"session", session, "requestID", req.RequestID, "err", err.Error())
	}
	turn := memory.Turn{
		Index:     next,
		Role:      "assistant",
		Content:   []memory.ContentBlock{{Type: "text", Text: stoppedTurnText}},
		CreatedAt: time.Now().UTC(),
	}
	if err := l.Memory.Append(ctx, turn); err != nil {
		return l.fail(ctx, spiceboxv1alpha1.ReasonAgentSessionMemoryDown, fmt.Sprintf("append stopped turn: %v", err))
	}
	slog.Default().Info("stopped at a person's request", "session", session, "requestID", req.RequestID)
	if l.Stopped != nil {
		l.Stopped(ctx, req)
	}
	l.emitLifecycleSignal(ctx, lifecycle.SigSessionIdle, map[string]string{"reason": "stopped"})
	l.emitLifecycleEvent(ctx, lifecyclecore.IdleYield{})
	l.fireSessionEnd(ctx, "idle")
	return l.idleWithWakeRecheck(ctx, spiceboxv1alpha1.ReasonAgentSessionAwaitingUserMsg)
}

// StoppedNotice is what the conversation reads when a stop landed. The
// requester is named by the channel's own mention token, which the listener
// stamped from the verified sender and so is safe as markup. A kind with no
// mention syntax gets no name: a display name is the sender's own text, and the
// notice's lead is rendered as live markup.
func StoppedNotice(req StopRequest) *notice.Notice {
	lead := "Stopped at a person's request"
	if req.RequesterMention != "" {
		lead = "Stopped at " + req.RequesterMention + "'s request"
	}
	return notice.New(categories.SessionStopped, notice.Args{
		Lead:     lead,
		Body:     "The agent stopped what it was doing and is waiting for the next message.",
		Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceParticipants},
	})
}
