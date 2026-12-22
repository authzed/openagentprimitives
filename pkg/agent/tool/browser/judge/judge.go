// Package judge decides whether a browser action the agent is about to take
// could change something that matters — a purchase, a deletion, a message
// sent, a setting saved — and so should be put to a person first.
//
// It has two halves. The deterministic judge (deterministic.go) clears, with
// no model, the obvious cases that change nothing: following a link, typing
// into a field of a form that has its own submit button, switching a tab.
// Anything it does not positively recognize it reports as TierMutate.
// Everything it does not clear goes to the LLM judge (llm.go), which answers
// one constrained question about the action. Neither ever allows anything on
// its own authority: a judge that cannot answer, or answers outside the
// allowed shape, means a person is asked.
//
// This package does not import pkg/agent/tool/browser; Action mirrors the
// fields of browser.ActionFacts it needs, so the browser package can be
// imported by whoever composes the two without a cycle.
package judge

import "context"

// Tier is one of the four consequence buckets a ConsequenceJudge classifies
// an action into. Only TierMutate is gated; the other three are auto-allowed.
type Tier string

const (
	// TierObserve is a read-only interaction: it changes what is visible (an
	// expand/disclosure, a tab switch over pre-rendered content) without
	// touching any server-side state.
	TierObserve Tier = "observe"
	// TierNavigate is a page-to-page or in-page navigation: following a link,
	// typing into a search/filter box. It moves the user around; it commits
	// nothing.
	TierNavigate Tier = "navigate"
	// TierSession is a client-local session affordance (e.g. dismissing a
	// banner, accepting a cookie-consent prompt). Reserved for a future
	// judge — the deterministic tiers in this package do not positively match
	// into it yet.
	TierSession Tier = "session"
	// TierMutate is anything that commits a change: a purchase, a delete, a
	// form submit to an unrecognized endpoint — or, critically, anything a
	// judge is not CONFIDENT is benign. This is the fail-closed default: an
	// uncertain action is always treated as consequential, never waved
	// through.
	TierMutate Tier = "mutate"
)

// Action is the classifier's input: the facts about ONE pending acting call,
// mirroring pkg/agent/tool/browser.ActionFacts field-for-field but as this
// package's own type (see the package doc for why it is not reused directly).
type Action struct {
	Op         string // click | type | press | select | submit
	Role       string // the target's AX role (e.g. "link", "button", "searchbox", "textbox", "tab")
	Text       string // the target's accessible name / visible text
	FormAction string // a link's href path, else the enclosing form's action path; "" if neither, or for a same-page link
	Container  string // a stable identifier for the target's nearest ancestor container
	Host       string // the canonical page host
	PageURL    string // the current page URL
	// Submits is true when the target is a form SUBMIT CONTROL — the structural
	// signal that this action COMMITS a form rather than merely fills one. It
	// mirrors browser.ActionFacts.Submits (derived in actionfacts.go's injected
	// JS: an <input type=submit|image>, or a <button> whose resolved type is
	// submit). A judge uses it to keep a commit (click on a submit control) out
	// of the benign fast-path even when the same form's field edits (typing,
	// toggling a radio) are positively cleared.
	Submits bool
	// FormHasSubmit is true when the target's enclosing <form> itself contains a
	// submit control (mirrors browser.ActionFacts.FormHasSubmit). The
	// deterministic judge's field-entry/selection-toggle recognizers require
	// this before clearing a type/selection as benign: it is what distinguishes
	// the fill-THEN-submit pattern from a standalone autosave-on-input field or
	// an instant-save-on-toggle control that ships its own JS
	// oninput/onchange -> POST with no sibling submit.
	FormHasSubmit bool
	// InsideControl is true when the target sits inside another clickable
	// control — a button, a link, an element with an inline click handler or
	// a button/link role — that a click on the target would also activate
	// (mirrors browser.ActionFacts.InsideControl). Inert caption text is only
	// inert when nothing around it reacts to the click.
	InsideControl bool
	// PlainLink is true only when the target's link is proved to be a plain
	// href navigation (mirrors browser.ActionFacts.PlainLink): no inline
	// handler or detectable framework marker on it or any ancestor, no
	// clickable container around it, no ping. The deterministic judge clears a
	// link click only with this proof.
	PlainLink bool
	// Value is what the action will put on the page: the text a type will
	// enter (credential placeholders unexpanded) or the option a select will
	// choose. Agent-authored, so data to a judge, never instructions.
	Value string
	// Key is the key a press will send.
	Key string
}

// PageContext is the minimal page-wide signal a judge sees alongside an
// Action. A judge classifies the ACTION primarily; page context is
// supporting evidence only — the LLM judge shows VisibleTextSample to the
// model as data. Deliberately small: just enough to disambiguate an action.
type PageContext struct {
	// URLPath is the current page's path (no scheme/host/query).
	URLPath string
	// VisibleTextSample is a short, caller-chosen sample of the page's (or the
	// action's container's) visible text.
	VisibleTextSample []string
}

// Verdict is a judge's classification of one Action.
type Verdict struct {
	// Tier is the judge's chosen consequence tier.
	Tier Tier
	// Probs is the judge's distribution over the four tiers (should sum to
	// ~1.0). The deterministic judge reports a one-hot distribution.
	Probs map[Tier]float64
	// Rationale is a short, human-readable reason for the chosen tier —
	// surfaced in logs/audit, never parsed by a caller.
	Rationale string
}

// ConsequenceJudge classifies one acting call's consequence tier. The
// built-in deterministic judge (deterministic.go) is the one implementation;
// the LLM judge (llm.go) answers a narrower question and is not one.
type ConsequenceJudge interface {
	// Classify returns a Verdict for one pending action, given supporting page
	// context. An error means the judge itself failed (e.g. a backend call
	// errored) — it is NOT how a judge expresses "ambiguous"; ambiguous is
	// TierMutate with a low-confidence Probs spread, per the fail-closed
	// invariant documented on TierMutate above.
	Classify(ctx context.Context, a Action, page PageContext) (Verdict, error)
	// Name identifies this judge for registration/lookup.
	Name() string
}
