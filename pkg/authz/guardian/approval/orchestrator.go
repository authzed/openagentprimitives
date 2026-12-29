// Package approval implements a per-runner-process orchestrator for
// tool-call approval pauses. The dispatch goroutine that detects "needs
// approval" calls Await, which (optionally) publishes the approval
// envelope and blocks on a per-request channel. The runner's NATS
// subscriber calls DeliverDecision when a KindToolApprovalApplied
// envelope arrives; the matching channel receives and Await returns.
package approval

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// Decision is the outcome of an approval request as delivered via the
// approval envelope back-channel.
type Decision struct {
	Approved bool

	// ApproverID is the approver's RAW external id — a Slack user id, an email,
	// whatever the channel calls them. It is for DISPLAY and audit text. It is
	// not a SpiceDB subject and is never canonical, so nothing may hand it to
	// an authorization call.
	ApproverID string

	// Approver is that same person as a structured principal, and it is what
	// any authorization question about them must be asked with.
	//
	// Both, because they answer different questions and collapsing them is what
	// broke: a delegation lookup took ApproverID, wrapped it in
	// identity.CanonicalUserID — a TYPE, so a conversion rather than an
	// encoding — and asked SpiceDB about `user:admin@ap.local`. SpiceDB refused
	// the object id, the lookup errored, the approval was discarded, and the
	// person who had just clicked Approve was told nothing and asked again.
	//
	// Zero value is a principal that cannot canonicalize, which fails closed.
	Approver identity.Principal

	Reason string
	// Action is a free-form, request-kind-specific refinement of the
	// approval outcome. For cold-start scope approvals it carries the
	// chosen button ("approve_cleaned" / "approve_original" /
	// "run_without_scope" / "deny"); the decider maps it to the matching
	// ColdStart action. Empty for mid-session approvals and tool-call
	// approvals, where Approved alone determines the outcome.
	Action string

	// ResponseSupplied reports that the decider typed a free-text answer for a
	// category that declares its response transient (a login code). The applied
	// envelope carries only this fact.
	ResponseSupplied bool

	// Response is that answer, when it reached this process: the Orchestrator
	// attaches it from the live KindInteractionResponse message (DeliverResponse)
	// before handing the decision to the waiter. ResponseSupplied with an empty
	// Response means the answer was lost, which is what a waiter sees after a
	// restart, when the decision it resumes on is a replay of the retained
	// resolution and the live message is long gone. A waiter must then fail the
	// step; it must never carry on as though no answer had been required.
	//
	// A secret. It is never logged, never returned as a tool result, and is
	// dropped from the Orchestrator the moment the waiter takes its decision.
	Response string
}

// Request describes a single approval pause. RequestID is the unique
// correlation ID expected on the inbound KindToolApprovalApplied
// envelope. SessionRef is informational and used for PendingForSession
// queries (e.g., session-shutdown cleanup). OnPublish, when non-nil, is
// invoked synchronously after the request is registered but before
// blocking on the decision; failures abort the await before the block.
type Request struct {
	RequestID  string
	SessionRef string
	OnPublish  func(ctx context.Context) error
}

// Orchestrator tracks in-flight approval requests inside a single runner
// process. It is safe for concurrent use.
type Orchestrator struct {
	mu      sync.Mutex
	pending map[string]chan Decision
	bySess  map[string]map[string]struct{}

	// responses holds a typed answer that arrived ahead of the decision it
	// belongs to, and held a decision that arrived ahead of its answer. Both are
	// keyed by request id, exist only for a request that is being awaited, and
	// are dropped when the await ends (forget).
	responses map[string]string
	held      map[string]heldDecision
	// delivered marks a request whose decision has already been handed to its
	// waiter. Anything arriving for it afterwards — a duplicate decision, a
	// late answer — has nothing to join and is dropped at once.
	delivered map[string]bool

	// responseGrace is how long a decision that says an answer was supplied
	// waits for that answer before it is delivered without one.
	responseGrace time.Duration
}

// heldDecision is a decision waiting for the typed answer it says was supplied.
type heldDecision struct {
	decision Decision
	timer    *time.Timer
}

// defaultResponseGrace bounds the wait for a typed answer that should already
// be here. channelsd publishes the answer immediately before the decision, on
// the same connection; the two arrive on different subscriptions, so the
// decision can overtake the answer by a dispatch, not by seconds. Long enough
// to absorb that, short enough that a runner resuming on a replayed decision
// (whose answer will never come) fails its step promptly.
const defaultResponseGrace = 5 * time.Second

// New returns an empty Orchestrator.
func New() *Orchestrator {
	return &Orchestrator{
		pending:       map[string]chan Decision{},
		bySess:        map[string]map[string]struct{}{},
		responses:     map[string]string{},
		held:          map[string]heldDecision{},
		delivered:     map[string]bool{},
		responseGrace: defaultResponseGrace,
	}
}

// SetResponseGrace overrides how long a decision waits for its typed answer.
// For tests and harnesses that must not wait out the default.
func (o *Orchestrator) SetResponseGrace(d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.responseGrace = d
}

// Await registers an approval request, optionally publishes it (via
// r.OnPublish), and blocks until DeliverDecision is called with the
// matching RequestID or ctx is cancelled. On ctx cancel, Await returns
// the ctx error and a Decision with Reason="timeout"; the request is
// also forgotten so DeliverDecision becomes a no-op.
func (o *Orchestrator) Await(ctx context.Context, r Request) (Decision, error) {
	if r.RequestID == "" {
		return Decision{}, fmt.Errorf("approval: empty RequestID")
	}
	ch := make(chan Decision, 1)
	o.mu.Lock()
	o.pending[r.RequestID] = ch
	if r.SessionRef != "" {
		if o.bySess[r.SessionRef] == nil {
			o.bySess[r.SessionRef] = map[string]struct{}{}
		}
		o.bySess[r.SessionRef][r.RequestID] = struct{}{}
	}
	o.mu.Unlock()

	defer o.forget(r.RequestID, r.SessionRef)

	if r.OnPublish != nil {
		if err := r.OnPublish(ctx); err != nil {
			return Decision{}, fmt.Errorf("publish approval request: %w", err)
		}
	}

	select {
	case d := <-ch:
		return d, nil
	case <-ctx.Done():
		return Decision{Reason: "timeout"}, ctx.Err()
	}
}

// DeliverDecision routes d to the Awaiter blocked on requestID, if any.
// Unknown / already-resolved request IDs are silently dropped — this is
// expected for late-arriving decisions on timed-out awaits.
//
// A decision that says a typed answer was supplied is delivered WITH that
// answer when DeliverResponse has already brought it, and otherwise held for
// responseGrace so an answer a dispatch behind can catch up. When the grace
// passes it is delivered without one, and the waiter treats the answer as lost.
func (o *Orchestrator) DeliverDecision(requestID string, d Decision) {
	o.mu.Lock()
	ch, ok := o.pending[requestID]
	if !ok || o.delivered[requestID] {
		o.mu.Unlock()
		return
	}
	if d.ResponseSupplied && d.Response == "" {
		if text, have := o.responses[requestID]; have {
			d.Response = text
			delete(o.responses, requestID)
		} else {
			// Held for its answer. A second delivery of the same decision while
			// it is held (a replay of the retained resolution racing the live
			// envelope) is a no-op: delivering it would put an answerless copy
			// ahead of the answer.
			if _, already := o.held[requestID]; !already {
				o.held[requestID] = heldDecision{
					decision: d,
					timer:    time.AfterFunc(o.responseGrace, func() { o.releaseHeld(requestID) }),
				}
			}
			o.mu.Unlock()
			return
		}
	}
	o.delivered[requestID] = true
	o.mu.Unlock()
	select {
	case ch <- d:
	default:
	}
}

// DeliverResponse brings the typed answer for requestID, from the live
// KindInteractionResponse message. It is kept only for a request that is being
// awaited right now: an answer for anything else is dropped unread, so a
// process that is not waiting on the request never holds the secret.
func (o *Orchestrator) DeliverResponse(requestID, text string) {
	o.mu.Lock()
	ch, ok := o.pending[requestID]
	if !ok || o.delivered[requestID] {
		// Not awaited, or its decision already went to the waiter without the
		// answer: nothing to join, so it is dropped, never stored.
		o.mu.Unlock()
		return
	}
	h, waiting := o.held[requestID]
	if !waiting {
		// The decision has not arrived yet; DeliverDecision will pick this up.
		o.responses[requestID] = text
		o.mu.Unlock()
		return
	}
	delete(o.held, requestID)
	o.delivered[requestID] = true
	o.mu.Unlock()
	h.timer.Stop()
	h.decision.Response = text
	select {
	case ch <- h.decision:
	default:
	}
}

// releaseHeld delivers a held decision whose typed answer did not arrive in
// time, without the answer.
func (o *Orchestrator) releaseHeld(requestID string) {
	o.mu.Lock()
	h, waiting := o.held[requestID]
	ch, ok := o.pending[requestID]
	delete(o.held, requestID)
	if waiting && ok {
		o.delivered[requestID] = true
	}
	o.mu.Unlock()
	if !waiting || !ok {
		return
	}
	select {
	case ch <- h.decision:
	default:
	}
}

// PendingForSession returns the number of currently-awaiting requests
// associated with sessionRef. Used by the runner to gate session
// shutdown on outstanding approvals.
func (o *Orchestrator) PendingForSession(sessionRef string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.bySess[sessionRef])
}

// PendingRequestIDsForSession returns the IDs of currently-awaiting
// requests for sessionRef. Order is unspecified.
func (o *Orchestrator) PendingRequestIDsForSession(sessionRef string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.bySess[sessionRef]
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	return out
}

func (o *Orchestrator) forget(requestID, sessionRef string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.pending, requestID)
	// Nothing outlives the await: an answer nobody took, or a held decision
	// whose waiter gave up, is dropped here.
	delete(o.responses, requestID)
	delete(o.delivered, requestID)
	if h, ok := o.held[requestID]; ok {
		h.timer.Stop()
		delete(o.held, requestID)
	}
	if sessionRef != "" {
		if set, ok := o.bySess[sessionRef]; ok {
			delete(set, requestID)
			if len(set) == 0 {
				delete(o.bySess, sessionRef)
			}
		}
	}
}
