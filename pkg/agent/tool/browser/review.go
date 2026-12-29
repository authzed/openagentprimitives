package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
)

// ReviewableAction is implemented by a browser tool whose acting calls are
// reviewed before they run (the runner's browser action review hook).
//
// The review and the action are separate steps — the review may wait minutes
// for a person — so the page can change in between. The tool closes that gap
// itself: the reviewer records the facts it judged for the call
// (ExpectReviewed), and when the call runs the tool re-reads them inside the
// same browser-session critical section as the action and refuses if they
// differ. Once review is required, an acting call with no recorded review is
// refused too.
type ReviewableAction interface {
	// ReviewFacts returns the facts of the action this call would take on the
	// current page. acting is false for a call that does not act on a page
	// (read, find, navigate…), which needs no review.
	ReviewFacts(ctx context.Context, args json.RawMessage) (facts ActionFacts, acting bool, err error)
	// ExpectReviewed records facts as what was judged for the call callID.
	ExpectReviewed(callID string, facts ActionFacts)
	// RequireReview makes every acting call of this tool's browser session
	// refuse to run without a recorded review.
	RequireReview()
}

var _ ReviewableAction = (*browserTool)(nil)

// maxPendingReviews caps how many recorded reviews a browser session keeps.
// A review is consumed when its call runs; one whose call never runs (denied
// by a person, timed out, or refused by a later hook) is never consumed, so
// without a cap the record would grow for as long as the session lives. The
// cap is far above the number of calls that can be awaiting approval at
// once; evicting the oldest only ever costs a refusal ("not reviewed"),
// never an unreviewed action.
const maxPendingReviews = 256

// reviewState is a browser session's record of reviewed calls.
type reviewState struct {
	mu       sync.Mutex
	required bool
	expected map[string]pendingReview
	seq      uint64
}

// pendingReview is one recorded review and the order it was recorded in.
type pendingReview struct {
	facts ActionFacts
	seq   uint64
}

func (r *reviewState) require() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.required = true
}

func (r *reviewState) expect(callID string, f ActionFacts) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.expected == nil {
		r.expected = map[string]pendingReview{}
	}
	r.seq++
	r.expected[callID] = pendingReview{facts: f, seq: r.seq}
	for len(r.expected) > maxPendingReviews {
		oldestID, oldest := "", uint64(0)
		for id, p := range r.expected {
			if oldestID == "" || p.seq < oldest {
				oldestID, oldest = id, p.seq
			}
		}
		delete(r.expected, oldestID)
	}
}

// take returns and forgets the review recorded for callID. required reports
// whether this session requires one at all.
func (r *reviewState) take(callID string) (f ActionFacts, ok, required bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.expected[callID]
	delete(r.expected, callID)
	return p.facts, ok, r.required
}

// reviewArgs are the arguments of an acting call a review reads.
type reviewArgs struct {
	Ref    string `json:"ref"`
	Text   string `json:"text"`
	Key    string `json:"key"`
	Option string `json:"option"`
}

// decodeReviewArgs reads an acting call's arguments through the same envelope
// reduction Execute and the authorization hook apply, so a call wrapped as
// {"operation_id":…,"args":{…}} is reviewed on the arguments it runs with.
func decodeReviewArgs(raw json.RawMessage) (reviewArgs, error) {
	var a reviewArgs
	if len(strings.TrimSpace(string(raw))) == 0 {
		return a, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return a, err
	}
	inner, err := json.Marshal(agenttool.UnwrapArgsEnvelope(m))
	if err != nil {
		return a, err
	}
	err = json.Unmarshal(inner, &a)
	return a, err
}

// ReviewFacts implements ReviewableAction.
func (t *browserTool) ReviewFacts(ctx context.Context, raw json.RawMessage) (ActionFacts, bool, error) {
	if !isActingOp(t.op) {
		return ActionFacts{}, false, nil
	}
	a, err := decodeReviewArgs(raw)
	if err != nil {
		return ActionFacts{}, true, fmt.Errorf("invalid arguments: %w", err)
	}
	f, err := t.sess.ActionFacts(ctx, t.op, a.Ref, a.Key)
	if err != nil {
		return ActionFacts{}, true, err
	}
	f.Value = reviewValue(t.op, a)
	return f, true, nil
}

func reviewValue(op string, a reviewArgs) string {
	switch op {
	case "type":
		return a.Text
	case "select":
		return a.Option
	default:
		return ""
	}
}

// ExpectReviewed implements ReviewableAction.
func (t *browserTool) ExpectReviewed(callID string, f ActionFacts) { t.sess.review.expect(callID, f) }

// RequireReview implements ReviewableAction.
func (t *browserTool) RequireReview() { t.sess.review.require() }

// errPageChanged is the refusal when the page no longer matches what was
// reviewed. Nothing was done.
var errPageChanged = errors.New("the page changed after this action was reviewed, so it was not taken; read the page again and retry")

// errNotReviewed is the refusal for an acting call nobody reviewed.
var errNotReviewed = errors.New("this action was not reviewed before it ran, so it was not taken")

// reviewedContext returns the context an acting call runs its operation with:
// one whose every critical section first re-reads the target's facts and
// refuses if they no longer match what was reviewed. ref and key are the
// call's arguments as Execute decoded them (envelope reduced). ok=false is a
// refusal, already formatted as the call's result.
func (t *browserTool) reviewedContext(ctx context.Context, ref, key string) (context.Context, agenttool.Result, bool) {
	expected, found, required := t.sess.review.take(agenttool.CallIDFrom(ctx))
	if !required {
		return ctx, agenttool.Result{}, true
	}
	if !found {
		return ctx, errResult("%v", errNotReviewed), false
	}
	op := t.op
	return withActionCheck(ctx, func(c context.Context) error {
		current, err := t.sess.actionFactsLocked(c, op, ref, key)
		if err != nil {
			return fmt.Errorf("%w (%v)", errPageChanged, err)
		}
		if !current.SameTarget(expected) {
			return errPageChanged
		}
		return nil
	}), agenttool.Result{}, true
}

type actionCheckKey struct{}

// withActionCheck makes every Session.do run under ctx call check first,
// inside the critical section, before the operation's own function.
func withActionCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, actionCheckKey{}, check)
}

func actionCheckFrom(ctx context.Context) func(context.Context) error {
	f, _ := ctx.Value(actionCheckKey{}).(func(context.Context) error)
	return f
}
