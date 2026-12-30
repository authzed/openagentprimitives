package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/tools/browserpolicy"
	"github.com/authzed/openagentprimitives/pkg/tools/browserschema"
)

const (
	// maxPageBytes is the read pagination budget per page.
	maxPageBytes = 16 * 1024
	// maxNameRunes caps one node's accessible name in find output, so 50
	// matches stay small. read prints names whole; the agent reads a long one
	// with read(ref=...) across pages.
	maxNameRunes = 512
	// navigateTimeout bounds a navigation (navigate / follow / back).
	navigateTimeout = 30 * time.Second
	// snapshotTimeout bounds an accessibility snapshot (read / find / screenshot).
	snapshotTimeout = 20 * time.Second
	// shortTimeout bounds a quick action (scroll, a ref resolve).
	shortTimeout = 10 * time.Second
	// pollInterval is how often wait_for re-snapshots.
	pollInterval = 250 * time.Millisecond

	waitMinTimeout     = 1 * time.Second
	waitMaxTimeout     = 30 * time.Second
	waitDefaultTimeout = 30 * time.Second

	// hostArgKey is the named-argument key the acting tools surface the current
	// page host under (via NamedArgs) and that the web_host check's
	// ResourceIDTemplate reads it back from. One constant keeps the two halves —
	// what the tool writes and what the check reads — from drifting apart.
	hostArgKey = "host"

	// requestHumanStepOp is the human-handoff op: it asks a person to complete a
	// sign-in step the agent cannot do itself. It is offered ONLY in act mode (it
	// is part of the login flow), but it is NOT a mutating acting op — it writes
	// nothing to the page — so it is deliberately absent from actingOpNames and
	// carries StateImpact Stateless, not External on web_host. See
	// browserTool.Permission.
	requestHumanStepOp = "request_human_step"

	// humanStepKindCode is request_human_step's kind that types a person's
	// login code into the page. Unlike the other kinds it writes to the page,
	// so it is authorized like an acting op (PermissionForCall).
	humanStepKindCode = "code"
)

// actingOpNames is the set of ops that reach and mutate external page state
// (spec §3.2). It is the single source of truth for which ops are "acting":
// synthesize.go offers them only in interaction=act, Permission() gates them
// External on the web_host slot, and NamedArgs surfaces the page host for them.
// Every other op is an observation (Passthrough).
var actingOpNames = map[string]bool{
	"type":   true,
	"click":  true,
	"press":  true,
	"select": true,
	"submit": true,
}

// isActingOp reports whether op reaches external page state and therefore
// authorizes External against the current page host.
func isActingOp(op string) bool { return actingOpNames[op] }

// namedKeys maps the key names an acting press call may use to the single
// control rune chromedp.KeyEvent encodes into the right DevTools key event.
// KeyEvent otherwise types its argument CHARACTER BY CHARACTER, so without this
// map press("Enter") would type the five letters E-n-t-e-r rather than pressing
// Return.
var namedKeys = map[string]string{
	"Enter":      kb.Enter,
	"Return":     kb.Enter,
	"Tab":        kb.Tab,
	"Escape":     kb.Escape,
	"Esc":        kb.Escape,
	"Backspace":  kb.Backspace,
	"Delete":     kb.Delete,
	"Del":        kb.Delete,
	"ArrowUp":    kb.ArrowUp,
	"ArrowDown":  kb.ArrowDown,
	"ArrowLeft":  kb.ArrowLeft,
	"ArrowRight": kb.ArrowRight,
	"Home":       kb.Home,
	"End":        kb.End,
	"PageUp":     kb.PageUp,
	"PageDown":   kb.PageDown,
	"Space":      " ",
}

// browserTool is one observation tool for a resolved BrowserToolbox. Every tool
// of a toolbox shares one *Session and one origin; op selects the behavior.
type browserTool struct {
	name        string
	op          string
	description string
	schema      json.RawMessage
	origin      string

	sess   *Session
	rtName string // the LLM-facing toolbox Name, embedded in the policy error text
	mode   string
	sites  []browserpolicy.Site

	// catalog backs query_logins only; nil/empty for every other op (and for
	// query_logins itself when the toolbox binds no identity, in which case
	// the op is never offered — see synthesize.go's queryLoginsOp gate).
	catalog []spiceboxv1alpha1.BrowserLoginRef

	// filler resolves {{login...}} placeholders for the type op, strictly inside
	// Execute so the transcript only ever records the placeholder. Shared across
	// a toolbox's tools (one per session, over the session's §5.3 hold).
	filler CredentialFiller

	// humanStep backs request_human_step only; nil for every other op (and for
	// request_human_step itself when the toolbox is synthesized without a
	// requester, e.g. a unit test — Execute guards nil rather than panicking).
	// The runner implements it over the approval host (pkg/agent/runner); a fake
	// satisfies it in tests.
	humanStep HumanStepRequester

	// offerCode admits request_human_step kind="code". True only when the
	// person answering the session's cards can type the code back
	// (OfferHumanStepCode); otherwise a code card could never be completed, so
	// the kind is neither in the schema nor accepted.
	offerCode bool
}

var (
	_ agenttool.Tool          = (*browserTool)(nil)
	_ agenttool.OriginTool    = (*browserTool)(nil)
	_ agenttool.Cancellable   = (*browserTool)(nil)
	_ agenttool.NamedCallArgs = (*browserTool)(nil)
	_ ScreenshotProvider      = (*browserTool)(nil)

	_ agenttool.PerCallPermission   = (*browserTool)(nil)
	_ agenttool.UntrustedSourceTool = (*browserTool)(nil)
)

// ScreenshotCapturer returns this tool's session as a BrowserScreenshotCapturer
// — every tool of a toolbox shares one *Session (see the browserTool doc
// comment), so any op's tool can hand the runner a capturer for the same live
// page. Returns nil only if the tool was synthesized without a session (a unit
// test), never in production wiring.
func (t *browserTool) ScreenshotCapturer() BrowserScreenshotCapturer {
	if t.sess == nil {
		return nil
	}
	return t.sess
}

// UntrustedSource is always true: every browser tool returns what a web page
// rendered, which is untrusted public content no matter which site the policy
// let the browser reach. An allowlisted site is one the agent may visit, not
// one whose text the agent may treat as instructions.
func (t *browserTool) UntrustedSource() bool { return true }

func (t *browserTool) Name() string                 { return t.name }
func (t *browserTool) Kind() agenttool.Kind         { return agenttool.KindMCP }
func (t *browserTool) Description() string          { return t.description }
func (t *browserTool) InputSchema() json.RawMessage { return t.schema }

// Permission for an OBSERVATION op is Passthrough: a browser read reaches
// external state but maps to no SpiceDB resource, so no per-tool Check is
// required — the gate's egress policy, not SpiceDB, authorizes which hosts the
// agent may reach.
//
// Permission for an ACTING op (click/press/select/submit) is External on the
// web_host slot: every one of these leaves the session and mutates the real
// site, so it must be satisfied by a human-approved slot grant for the current
// page host and nothing else. The instance is the page host, surfaced by
// NamedArgs under hostArgKey — it is PAGE STATE, not a model argument, so the
// model cannot name a host it is not actually on. An empty host (about:blank /
// no page) resolves the template to "", which the External check treats as an
// UnresolvedResource denial (fail-closed), never a silent allow.
//
// Shaped like git push's external check (toolkits/git.yaml), with the one
// difference a host forces: the resource id is the canonical page host
// (Session.CurrentHost runs browserpolicy.CanonicalHost), which is NOT a legal
// SpiceDB object id as-is. SpiceDB's object-id charset forbids dots and every
// real hostname has them, so `web_host:example.com` is rejected with
// InvalidArgument — the acting feature could never authorize against real SpiceDB
// without escaping. ResourceIDTransforms therefore runs browserschema's canonical
// chain (spicedb_escape: "." → "=2E"), the SAME chain the AgentClass reconciler
// publishes onto web_host's resolvedSlot so the grant-write legs mint the
// identical id. spicedb_escape is INJECTIVE, so the plan-gate card can keep
// DISPLAYING the raw host (derivedInstanceID drops the escape for display) while
// the grant is written on the escaped id, and the card stays a truthful claim
// about exactly which host was approved.
func (t *browserTool) Permission() authz.Permission {
	// request_human_step is offered only in act mode but is NOT a page mutation:
	// it posts a human-in-the-loop card (confirm) or a notice (captcha) and
	// reaches no external page state. Its authorization IS the human login_human_step
	// card it publishes (DecideApprovers, re-checked server-side), so it needs no
	// web_host slot gate — layering one would be a redundant second human gate for
	// one handoff. Stateless, exactly like set_preference, whose confirm is also its
	// own gate. The one exception is kind="code", which types into the page and
	// is authorized like type; PermissionForCall answers for that call.
	if t.op == requestHumanStepOp {
		return authz.Permission{StateImpact: authz.Stateless}
	}
	if !isActingOp(t.op) {
		return authz.Permission{StateImpact: authz.Passthrough}
	}
	return actPermission()
}

// PermissionForCall answers for the one request_human_step call that DOES write
// to the page: kind="code", which types a person's login code into the element
// ref names. That is a page mutation exactly like type, so it is authorized
// exactly like type — External on web_host#act for the page host NamedArgs
// surfaces. A code that goes to whatever page is open, with no check on which
// site that is, would let a model that can steer the browser collect a one-time
// code for any reachable host. Every other call (and every other op) answers
// ok=false and falls back to Permission.
func (t *browserTool) PermissionForCall(args map[string]any) (authz.Permission, bool) {
	if !isHumanCodeCall(t.op, args) {
		return authz.Permission{}, false
	}
	return actPermission(), true
}

// isHumanCodeCall reports whether a call is request_human_step with kind="code".
func isHumanCodeCall(op string, args map[string]any) bool {
	if op != requestHumanStepOp {
		return false
	}
	return humanStepKind(args) == humanStepKindCode
}

// humanStepKind is the one reading of request_human_step's kind, shared by the
// authorization gate and Execute. It matches the key exactly: encoding/json
// decodes a struct field case-insensitively, so a {"Kind":"code"} the gate read
// as no kind would otherwise run as kind="code" with no web_host check.
func humanStepKind(args map[string]any) string {
	kind, _ := args["kind"].(string)
	return kind
}

// writesPage reports whether a call mutates the page and so is authorized
// against the page host: every acting op, and request_human_step kind="code".
func writesPage(op string, args map[string]any) bool {
	return isActingOp(op) || isHumanCodeCall(op, args)
}

// pinsHost reports whether the host NamedArgs read is noted and re-checked when
// the call lands: every call that writes the page. An approval wait (or a
// person answering a code prompt) can last minutes, and the page can move to
// another site meanwhile. A ref alone does not tie a call to the page it was
// read on: the refs are dropped when the document changes, but the host check
// is the authorization's own binding, so it is compared directly rather than
// inferred from ref bookkeeping.
func pinsHost(op string, args map[string]any) bool {
	return writesPage(op, args)
}

// movedFrom reports whether the page, read in the caller's critical section,
// is no longer on the host this call was authorized for. A call never
// authorized through NamedArgs (noted=false) has no host to pin to.
func movedFrom(c context.Context, authorized string, noted bool) bool {
	return noted && hostInLock(c) != authorized
}

// movedResult is the refusal for an acting call whose page moved to another
// site after it was authorized.
func movedResult(op string) agenttool.Result {
	return errResult("the page moved to another site after this %s was authorized, so nothing was done; read the page again", op)
}

// actPermission is the External web_host#act check every page-writing call
// authorizes against.
func actPermission() authz.Permission {
	return authz.Permission{
		StateImpact: authz.External,
		Check: &authz.PermissionCheck{
			ResourceType:       browserschema.WebHostType,
			Permission:         browserschema.ActPermission,
			ResourceIDTemplate: "{" + hostArgKey + "}",
			// Escape the host into a legal SpiceDB object id — dots are illegal in
			// one. Sourced from browserschema so the check path and every
			// grant-write leg derive the identical id. See Permission's doc.
			ResourceIDTransforms: browserschema.WebHostValueTransforms(),
			ResourceIDHint: "this acts on the page the browser is currently on; open an http(s) page with navigate first — " +
				"about:blank or no page has no host to authorize against",
		},
	}
}
func (t *browserTool) PermissionVariants() []authz.PermissionVariant { return nil }

// NamedArgs surfaces the current page host under hostArgKey so an acting op's
// web_host check resolves its resource instance from PAGE STATE rather than from
// a model argument. The host is written LAST so it wins over any "host" key the
// model may have put in the call — the page the browser is on is a fact, not
// something the caller gets to assert.
//
// For an observation op the args pass through unchanged (ok=true): those tools
// are Passthrough and resolve no resource, so there is nothing to surface and no
// reason to spend a round-trip reading the live location on the authz path.
//
// ok is always true: a browser call's arguments are plain JSON that always
// parse, unlike a sandbox argv. CurrentHost returning "" is NOT a parse failure
// — it is the fail-closed empty instance the External check denies on — so it is
// reported as a resolved (empty) host, not as ok=false.
func (t *browserTool) NamedArgs(args map[string]any) (map[string]any, bool) {
	if !writesPage(t.op, args) {
		return args, true
	}
	out := make(map[string]any, len(args)+1)
	for k, v := range args {
		out[k] = v
	}
	host := t.sess.CurrentHost()
	if pinsHost(t.op, args) {
		// The host this call is authorized for is noted here and checked when
		// it lands, in the same critical section that acts on the page.
		t.sess.noteAuthorizedHost(callKey(t.op, args), host)
	}
	out[hostArgKey] = host
	return out, true
}

// Origin is shared across one toolbox's tools so toolguard's origin-level
// circuit breaker treats them as a single upstream.
func (t *browserTool) Origin() string { return t.origin }

// Cancel tears down the shared browser connection, interrupting any in-flight
// call and releasing its goroutines; the next tool call reconnects lazily.
func (t *browserTool) Cancel(context.Context) error {
	t.sess.Close()
	return nil
}

// Execute parses the tool's flat arguments and dispatches by op. Tool-level
// failures (bad scheme, policy refusal, stale ref) are returned as IsError
// results, never as a Go error — a Go error is reserved for a runner-side
// dispatch fault.
func (t *browserTool) Execute(ctx context.Context, raw json.RawMessage, _ *agenttool.SessionContext) (agenttool.Result, error) {
	var a struct {
		URL            string `json:"url"`
		Page           int    `json:"page"`
		Ref            string `json:"ref"`
		Text           string `json:"text"`
		Direction      string `json:"direction"`
		TimeoutSeconds int    `json:"timeout_seconds"`
		Filter         string `json:"filter"`
		Host           string `json:"host"`
		Key            string `json:"key"`
		Option         string `json:"option"`
		Kind           string `json:"kind"`
		Prompt         string `json:"prompt"`
	}
	// Read the call through the same envelope reduction the authorization hook
	// applies, so what runs is what was authorized. A call wrapped as
	// {"operation_id":…,"args":{…}} is authorized on the inner map; reading the
	// outer object here would act on arguments the check never saw (a
	// kind="code" the check read as no kind, a press keyed differently from the
	// one NamedArgs noted).
	var args map[string]any
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return errResult("invalid arguments: %v", err), nil
		}
		args = agenttool.UnwrapArgsEnvelope(args)
		inner, err := json.Marshal(args)
		if err != nil {
			return errResult("invalid arguments: %v", err), nil
		}
		if err := json.Unmarshal(inner, &a); err != nil {
			return errResult("invalid arguments: %v", err), nil
		}
	}
	// The kind decides whether the call types into the page, so it is taken
	// from the map the gate read, never from the case-insensitive struct decode.
	a.Kind = humanStepKind(args)
	key := callKey(t.op, args)
	if isActingOp(t.op) {
		reviewed, refusal, ok := t.reviewedContext(ctx, a.Ref, a.Key)
		if !ok {
			return refusal, nil
		}
		return t.act(ctx, reviewed, a.Ref, a.Text, a.Key, a.Option, key), nil
	}
	switch t.op {
	case "navigate":
		if a.URL == "" {
			return errResult("navigate requires a url"), nil
		}
		return t.navigateTo(ctx, a.URL), nil
	case "read":
		return t.read(ctx, a.Page, a.Ref), nil
	case "find":
		return t.find(ctx, a.Text), nil
	case "screenshot":
		return t.screenshot(ctx, a.Ref), nil
	case "follow":
		return t.follow(ctx, a.Ref), nil
	case "scroll":
		return t.scroll(ctx, a.Direction, a.Ref), nil
	case "back":
		return t.back(ctx), nil
	case "wait_for":
		return t.waitFor(ctx, a.Text, a.Ref, a.TimeoutSeconds), nil
	case "query_logins":
		return t.queryLogins(a.Filter, a.Host, a.Page), nil
	case requestHumanStepOp:
		return t.requestHumanStep(ctx, a.Kind, a.Prompt, a.Ref, key), nil
	default:
		return errResult("unknown browser tool %q", t.op), nil
	}
}

// act runs one acting op. The op runs under reviewed, whose critical sections
// first confirm the page still matches what was reviewed; the after-action
// work runs under ctx, since the action itself changes the page.
func (t *browserTool) act(ctx, reviewed context.Context, ref, text, key, option, callKey string) agenttool.Result {
	var res agenttool.Result
	switch t.op {
	case "type":
		res = t.typeInto(reviewed, ref, text, callKey)
	case "click":
		res = t.click(reviewed, ref, callKey)
	case "press":
		res = t.press(reviewed, key, callKey)
	case "select":
		res = t.selectOption(reviewed, ref, option, callKey)
	case "submit":
		res = t.submit(reviewed, ref, callKey)
	default:
		return errResult("unknown browser tool %q", t.op)
	}
	return t.afterAct(ctx, res)
}

// StateCapturer is implemented by a browser tool whose toolbox is `persistent`:
// it captures the live cookie jar + localStorage into the per-session state
// Secret. The runner calls it on graceful stop (SIGTERM) so the last login state
// precedes a reap (spec §2.3). Every tool of one toolbox shares one Session, so
// the runner dedupes by Origin and calls this once per toolbox. An `ephemeral`
// toolbox's tool implements it as a no-op (nil store), so a type assertion that
// matches is always safe to invoke.
type StateCapturer interface {
	CaptureState(ctx context.Context) error
}

var _ StateCapturer = (*browserTool)(nil)

// CaptureState implements StateCapturer: it persists the shared Session's state.
// A no-op for an ephemeral toolbox. Returned errors let the runner log-and-continue.
func (t *browserTool) CaptureState(ctx context.Context) error {
	return t.sess.captureAndPersist(ctx)
}

// afterAct persists session state after a successful acting call for a
// `persistent` toolbox (spec §2.3 "after every acting tool call"). Best-effort:
// a capture failure is LOGGED with toolbox + host context and the acting result
// is returned UNCHANGED — a persistence blip must never turn a successful page
// action into a tool error (repo rule: log + continue; the next call retries).
// A no-op for an ephemeral toolbox (nil store), so the common case costs one
// nil-check.
func (t *browserTool) afterAct(ctx context.Context, res agenttool.Result) agenttool.Result {
	if err := t.sess.captureAndPersist(ctx); err != nil {
		slog.Warn("browser: capture after acting call failed; continuing",
			"toolbox", t.rtName, "op", t.op, "host", t.sess.CurrentHost(), "err", err.Error())
	}
	return res
}

// requestHumanStep asks a person to complete a sign-in step the agent cannot do
// itself. It returns a STATUS only — never a code or secret.
//
//   - kind=="confirm": post a login_human_step card with a Done button and BLOCK
//     until the person confirms, declines, or the approval window lapses (a push
//     approval, say). A timeout is fail-closed: the call reports "timed out", it
//     does NOT silently succeed.
//   - no kind (or "captcha"): the agent hit a CAPTCHA or other step it cannot do.
//     Surface a one-way notice and report that human intervention is needed. This
//     does not block — a person takes over out of band.
//
// kind=="code" (ref REQUIRED): post a login_human_step card asking the person to
// type an emailed/SMS code, BLOCK until they answer, then type the code into the
// element `ref` names via the CDP fill path — the same InsertText the type op uses,
// but sourced from the human's code, not a vault credential. The code is typed by
// THIS tool (the runner), never by a model-issued type call, and the result is a
// STATUS only: the code never enters the tool result, the transcript, a log, or the
// model's context. A timeout is fail-closed.
func (t *browserTool) requestHumanStep(ctx context.Context, kind, prompt, ref, callKey string) agenttool.Result {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return errResult("request_human_step requires a prompt describing what the person should do")
	}
	if t.humanStep == nil {
		// Hand-built tool with no requester (a unit test), or a session with no
		// human-step wiring. Fail loud rather than nil-panic.
		return errResult("request_human_step is unavailable: no human-step requester is configured for this session")
	}

	switch kind {
	case "confirm":
		outcome, err := t.humanStep.Confirm(ctx, prompt, t.ScreenshotCapturer())
		if err != nil {
			return errResult("request_human_step failed: %v", err)
		}
		switch {
		case outcome.Approved:
			// Status only — the tool never reveals how the step was completed.
			return okResult("the person confirmed the sign-in step; you can continue")
		case outcome.Denied:
			return errResult("request_human_step: the person declined to complete the sign-in step")
		case outcome.TimedOut:
			// Fail-closed: a lapsed deadline is NOT a success.
			return errResult("request_human_step: timed out waiting for the person to complete the sign-in step")
		default:
			return errResult("request_human_step: no decision was recorded")
		}
	case humanStepKindCode:
		if !t.offerCode {
			return errResult("request_human_step: kind=\"code\" is not available in this session, because its channel cannot collect a typed code from a person; use kind=\"confirm\" for a step the person can finish on their own, or omit kind to ask someone to take over")
		}
		return t.requestHumanStepCode(ctx, prompt, ref, callKey)
	case "", "captcha":
		// No actionable kind: a CAPTCHA, or any step the agent cannot do. Surface a
		// notice and tell the model a person must step in.
		if err := t.humanStep.Captcha(ctx, prompt); err != nil {
			return errResult("request_human_step: could not notify anyone that human intervention is needed: %v", err)
		}
		return errResult("request_human_step: this step needs a person and cannot be completed automatically; a notice has been sent asking someone to take over in the browser")
	default:
		return errResult("request_human_step: unknown kind %q — use \"confirm\", or omit kind to report a CAPTCHA or other step needing a person", kind)
	}
}

// liveHost reads the canonical host of the page the browser is on. A tool with
// no session (a unit test) has no page and answers "".
func (t *browserTool) liveHost(ctx context.Context) (string, error) {
	if t.sess == nil {
		return "", nil
	}
	var host string
	if err := t.sess.do(ctx, shortTimeout, func(c context.Context) error {
		host = hostInLock(c)
		return nil
	}); err != nil {
		return "", err
	}
	if host == "" {
		return "", fmt.Errorf("the page is not on a site")
	}
	return host, nil
}

// requestHumanStepCode drives the kind:code handoff: block for the person's typed
// code, then type it into the element `ref` names. ref is REQUIRED (the code has to
// go somewhere), checked before blocking a human. The result is a STATUS only; the
// code is never echoed into the result, and the field it was typed into is marked
// for C5 blanking so a later read/screenshot does not surface it either.
func (t *browserTool) requestHumanStepCode(ctx context.Context, prompt, ref, callKey string) agenttool.Result {
	if ref == "" {
		return errResult("request_human_step: kind=\"code\" requires a ref naming the input to type the code into — read the page first and pass the code field's ref")
	}
	// The card names the site the page is on, so the person sees where their
	// code will be typed before they give it. That is the host the call was
	// authorized for, and typeHumanCode refuses to type anywhere else.
	host, err := t.liveHost(ctx)
	if err != nil {
		return errResult("request_human_step: could not tell which site the page is on, so no code was asked for: %v", err)
	}
	outcome, err := t.humanStep.RequestCode(ctx, prompt, host, t.ScreenshotCapturer())
	if err != nil {
		return errResult("request_human_step failed: %v", err)
	}
	switch {
	case outcome.TimedOut:
		// Fail-closed: a lapsed deadline is NOT a success, and nothing is typed.
		return errResult("request_human_step: timed out waiting for the person to provide the code")
	case outcome.Denied:
		return errResult("request_human_step: the person declined to provide the code")
	case outcome.Approved:
		if outcome.CodeLost {
			// The person answered, but the code was delivered once and this
			// runner was not there to receive it. Nothing is typed. A login code
			// is single-use and short-lived, so replaying it would not be valid
			// even if it had been kept; the only way forward is a fresh one.
			return errResult("request_human_step: the person provided a code, but it did not reach the browser (the session restarted while it was being delivered) and it was not kept; nothing was entered. Call request_human_step again to ask for a new code")
		}
		if outcome.Code == "" {
			// Approved but no code supplied — fail closed rather than type nothing
			// and report success.
			return errResult("request_human_step: the person approved but provided no code")
		}
		// The runner types the human's code into the page here — NOT a model-issued
		// type call. The code never enters the tool result below.
		if res := t.typeHumanCode(ctx, ref, outcome.Code, callKey); res.IsError {
			return res
		}
		return okResult(fmt.Sprintf("the person provided the code; it was entered into ref %s", ref))
	default:
		return errResult("request_human_step: no decision was recorded")
	}
}

// typeHumanCode focuses the element `ref` names and inserts `code` via the same
// CDP InsertText path typeInto uses for a vault credential — but the source here is
// the human's typed code, and there is no {{login...}} placeholder or password-slot
// gate to apply. The model chose the field (ref), so the call was authorized
// against the page host like any acting op (PermissionForCall), and the code
// lands only on the host that authorization was for: the person may take minutes
// to answer, and a page that moved to another site meanwhile does not receive it.
// The filled field is marked for C5 blanking: the code is a secret, so a
// subsequent read/screenshot must not reveal it. The returned Result never
// contains `code`.
func (t *browserTool) typeHumanCode(ctx context.Context, ref, code, callKey string) agenttool.Result {
	var backendNodeID int64
	var handled *agenttool.Result
	if runErr := t.sess.doPage(ctx, shortTimeout, func(c context.Context) error {
		if authorized, noted := t.sess.takeAuthorizedHost(callKey); noted {
			if here := hostInLock(c); here != authorized {
				r := errResult("request_human_step: the page moved to another site while waiting for the code, so the code was not entered; nothing was typed. Navigate back and call request_human_step again")
				handled = &r
				return nil
			}
		}
		e, ok := t.sess.lookupRef(ref)
		if !ok {
			r := errResult("ref %s is stale; call read again", ref)
			handled = &r
			return nil
		}
		backendNodeID = e.backendNodeID
		// The code is a secret: blank the field so read/find/screenshot redact it
		// until a real navigation clears the blanking (spec §3.6), exactly as a
		// filled credential field is treated. Marked here, under the browser lock
		// and BEFORE the insert, so no other browser operation (an approval
		// screenshot of a concurrent tool call) can see the field filled but not
		// yet blanked. A failed insert only over-redacts.
		if err := t.sess.markSecretField(c, backendNodeID); err != nil {
			return err
		}
		return replaceFieldText(c, backendNodeID, code)
	}); runErr != nil {
		// runErr carries only the CDP transport error, never the code value.
		return errResult("entering the code failed: %v", runErr)
	}
	if handled != nil {
		return *handled
	}
	return okResult(fmt.Sprintf("entered the code into ref %s", ref))
}

// decide evaluates host against the toolbox's egress policy.
func (t *browserTool) decide(host string) browserpolicy.Decision {
	return browserpolicy.Decide(t.mode, t.sites, host)
}

// policyError renders the verbatim policy-refusal contract text.
func (t *browserTool) policyError(host, rule string) agenttool.Result {
	return errResult("host %s is not allowed by browser toolbox %s (rule: %s)", host, t.rtName, rule)
}

// navigateTo pre-checks scheme + host policy BEFORE touching Chrome, then
// navigates. A proxy-denied load (a redirect to an off-policy host) is reported
// as the policy error rather than the Chrome error page.
func (t *browserTool) navigateTo(ctx context.Context, rawURL string) agenttool.Result {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return errResult("only http and https URLs can be opened")
	}
	host := u.Hostname()
	if dec := t.decide(host); !dec.Allowed {
		return t.policyError(host, dec.Rule)
	}

	var out agenttool.Result
	runErr := t.sess.do(ctx, navigateTimeout, func(c context.Context) error {
		t.sess.resetBlocked()
		// The page the refs describe is gone once the navigation starts, even if
		// it then fails on Chrome's error page, so drop them up front.
		t.sess.clearRefs()
		var navErrText string
		if e := runAction(c, func(ac context.Context) error {
			_, _, et, _, e := page.Navigate(rawURL).Do(ac)
			navErrText = et
			return e
		}); e != nil {
			return e
		}
		if navErrText != "" {
			if isProxyUnreachable(navErrText) {
				// Chrome never reached its egress gate, so no host was judged at
				// all. Calling this a policy refusal would send the agent and the
				// user looking for a rule that does not exist.
				out = errResult("navigation failed: browser toolbox %s could not reach its egress gate (%s); this is a browser fault, not a policy decision about %s",
					t.rtName, navErrText, host)
				return nil
			}
			if isProxyDenial(navErrText) {
				// A host in the (possibly redirected) chain was denied by the
				// gate's egress proxy. Name the real blocked host when the
				// network listener captured it; else fall back to the landed URL.
				bh := t.sess.blockedHost()
				if bh == "" {
					bh = t.landedHost(c, host)
				}
				rule := t.decide(bh).Rule
				if rule == "" {
					rule = "blocked by egress policy"
				}
				out = t.policyError(bh, rule)
				return nil
			}
			out = errResult("navigation failed: %s", navErrText)
			return nil
		}
		finalURL, title := t.locationTitle(c)
		// A navigate/back leaves the old page behind, and with it any field a
		// credential placeholder was typed into — clear the blanking alongside
		// refs so a fresh page is read/screenshotted normally (spec §3.6).
		t.sess.clearBlanked()
		t.sess.pageLoaded()
		out = okResult(fmt.Sprintf("loaded %s — title: %s", finalURL, title))
		return nil
	})
	if runErr != nil {
		return errResult("navigation failed: %v", runErr)
	}
	return out
}

// landedHost best-effort reads the host Chrome ended on after a failed
// navigation, for naming the policy error; falls back to the requested host.
func (t *browserTool) landedHost(c context.Context, fallback string) string {
	var loc string
	_ = runAction(c, func(ac context.Context) error { return chromedp.Location(&loc).Do(ac) })
	if lu, e := url.Parse(loc); e == nil && lu.Hostname() != "" {
		return lu.Hostname()
	}
	return fallback
}

// locationTitle reads the current URL and title, ignoring individual errors
// (either may be empty on an odd page without failing the whole navigation).
func (t *browserTool) locationTitle(c context.Context) (string, string) {
	var loc, title string
	_ = runAction(c, func(ac context.Context) error {
		_ = chromedp.Location(&loc).Do(ac)
		_ = chromedp.Title(&title).Do(ac)
		return nil
	})
	return loc, title
}

func (t *browserTool) read(ctx context.Context, pageNum int, ref string) agenttool.Result {
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, snapshotTimeout, func(c context.Context) error {
		var startBackend int64
		if ref != "" {
			e, ok := t.sess.lookupRef(ref)
			if !ok {
				out = errResult("ref %s is stale; call read again", ref)
				return nil
			}
			startBackend = e.backendNodeID
		}
		lines, refs, e := snapshot(c, &t.sess.numbering, startBackend, t.sess.snapValues())
		if e != nil {
			return e
		}
		t.sess.setRefs(refs)
		pages := paginate(renderOutline(lines), maxPageBytes)
		p := pageNum
		if p <= 0 {
			p = 1
		}
		if p > len(pages) {
			out = errResult("page %d is out of range", p)
			return nil
		}
		out = okResult(fmt.Sprintf("%s\n\npage %d of %d", pages[p-1], p, len(pages)))
		return nil
	})
	if runErr != nil {
		return errResult("read failed: %v", runErr)
	}
	return out
}

func (t *browserTool) find(ctx context.Context, text string) agenttool.Result {
	if strings.TrimSpace(text) == "" {
		return errResult("find requires non-empty text")
	}
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, snapshotTimeout, func(c context.Context) error {
		lines, refs, e := snapshot(c, &t.sess.numbering, 0, t.sess.snapValues())
		if e != nil {
			return e
		}
		t.sess.setRefs(refs)
		needle := strings.ToLower(text)
		matched := make([]string, 0, 50)
		for _, ln := range lines {
			if strings.Contains(strings.ToLower(ln.name), needle) {
				// renderLine (not a bare role/name format) so a blanked field's
				// matched line carries the same redaction marker read's outline
				// does — find must not reveal what read would not (spec §3.6).
				matched = append(matched, renderLine(ln))
				if len(matched) >= 50 {
					break
				}
			}
		}
		if len(matched) == 0 {
			out = okResult(fmt.Sprintf("no matches for %q", text))
			return nil
		}
		out = okResult(strings.Join(matched, "\n"))
		return nil
	})
	if runErr != nil {
		return errResult("find failed: %v", runErr)
	}
	return out
}

func (t *browserTool) follow(ctx context.Context, ref string) agenttool.Result {
	if ref == "" {
		return errResult("follow requires a ref")
	}
	var handled *agenttool.Result
	var href string
	runErr := t.sess.doPage(ctx, snapshotTimeout, func(c context.Context) error {
		e, ok := t.sess.lookupRef(ref)
		if !ok {
			r := errResult("ref %s is stale; call read again", ref)
			handled = &r
			return nil
		}
		if e.role != "link" {
			r := errResult("ref %s is not a link", ref)
			handled = &r
			return nil
		}
		var node *cdp.Node
		if ae := runAction(c, func(ac context.Context) error {
			var e2 error
			node, e2 = dom.DescribeNode().WithBackendNodeID(cdp.BackendNodeID(e.backendNodeID)).Do(ac)
			return e2
		}); ae != nil {
			return ae
		}
		base, _ := t.locationTitle(c)
		href = resolveHref(base, attrValue(node, "href"))
		return nil
	})
	if runErr != nil {
		return errResult("follow failed: %v", runErr)
	}
	if handled != nil {
		return *handled
	}
	if href == "" {
		return errResult("ref %s has no link target", ref)
	}
	return t.navigateTo(ctx, href)
}

func (t *browserTool) back(ctx context.Context) agenttool.Result {
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, navigateTimeout, func(c context.Context) error {
		if e := navigateBack(c); e != nil {
			return e
		}
		finalURL, title := t.locationTitle(c)
		t.sess.clearRefs()
		// A navigate/back leaves the old page behind, and with it any field a
		// credential placeholder was typed into — clear the blanking alongside
		// refs so a fresh page is read/screenshotted normally (spec §3.6).
		t.sess.clearBlanked()
		if lu, e := url.Parse(finalURL); e == nil && lu.Hostname() != "" {
			if dec := t.decide(lu.Hostname()); !dec.Allowed {
				out = t.policyError(lu.Hostname(), dec.Rule)
				return nil
			}
		}
		out = okResult(fmt.Sprintf("loaded %s — title: %s", finalURL, title))
		return nil
	})
	if runErr != nil {
		return errResult("back failed: %v", runErr)
	}
	return out
}

func (t *browserTool) scroll(ctx context.Context, direction, ref string) agenttool.Result {
	if ref == "" && direction != "up" && direction != "down" {
		return errResult(`scroll requires direction "up" or "down" (or a ref to scroll into view)`)
	}
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, shortTimeout, func(c context.Context) error {
		if ref != "" {
			e, ok := t.sess.lookupRef(ref)
			if !ok {
				out = errResult("ref %s is stale; call read again", ref)
				return nil
			}
			if ae := runAction(c, func(ac context.Context) error {
				return dom.ScrollIntoViewIfNeeded().WithBackendNodeID(cdp.BackendNodeID(e.backendNodeID)).Do(ac)
			}); ae != nil {
				return ae
			}
			out = okResult(fmt.Sprintf("scrolled ref %s into view", ref))
			return nil
		}
		delta := "window.innerHeight"
		if direction == "up" {
			delta = "-window.innerHeight"
		}
		var ignore int
		if ae := runAction(c, func(ac context.Context) error {
			return chromedp.Evaluate("window.scrollBy(0, "+delta+"); 0", &ignore).Do(ac)
		}); ae != nil {
			return ae
		}
		out = okResult("scrolled " + direction)
		return nil
	})
	if runErr != nil {
		return errResult("scroll failed: %v", runErr)
	}
	return out
}

// screenshot captures a PNG (validating ref/page state along the way — the
// box-model lookup above fails loudly on a stale ref) but does NOT return the
// image bytes to the model: agenttool.Result carries only text today, so a
// base64 data-URI would just be an unrenderable, budget-burning text blob. The
// capture is kept — it is still useful as a liveness/validity check — and the
// result is a short text stub instead. acceptsImages (synthesize.go) still
// gates whether this tool is offered at all; that plumbing is correct as-is
// and is exactly what should flip this stub over to real image delivery once
// agenttool.Result grows an image field.
func (t *browserTool) screenshot(ctx context.Context, ref string) agenttool.Result {
	// Refused while ANY credential-filled field is still blanked (spec §3.6) —
	// global, not scoped to ref: a screenshot of one element would still render
	// the rest of the page's pixels including the filled field, so the refusal
	// does not depend on which element ref names. Checked before touching Chrome
	// at all, matching navigateTo's policy pre-check. The blanked set clears only
	// on a real navigation (navigate/back/follow), so after a submit that
	// navigated the agent re-enables screenshot by navigating; until then this may
	// over-refuse — deliberately fail-safe, refusing a screenshot is always the
	// safe direction.
	if t.sess.anyBlanked() {
		return errResult("screenshot refused: a credential-filled field is still on the page and the form " +
			"has not been submitted; submit the form or navigate away before capturing a screenshot")
	}
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, snapshotTimeout, func(c context.Context) error {
		var data []byte
		if ref != "" {
			e, ok := t.sess.lookupRef(ref)
			if !ok {
				out = errResult("ref %s is stale; call read again", ref)
				return nil
			}
			var box *dom.BoxModel
			if ae := runAction(c, func(ac context.Context) error {
				var e2 error
				box, e2 = dom.GetBoxModel().WithBackendNodeID(cdp.BackendNodeID(e.backendNodeID)).Do(ac)
				return e2
			}); ae != nil {
				return ae
			}
			if ae := runAction(c, func(ac context.Context) error {
				var e2 error
				data, e2 = page.CaptureScreenshot().WithClip(clipFromBox(box)).Do(ac)
				return e2
			}); ae != nil {
				return ae
			}
		} else {
			if ae := runAction(c, func(ac context.Context) error {
				var e2 error
				data, e2 = page.CaptureScreenshot().Do(ac)
				return e2
			}); ae != nil {
				return ae
			}
		}
		out = okResult(fmt.Sprintf("screenshot captured (%d bytes PNG); image delivery to the model is not yet supported", len(data)))
		return nil
	})
	if runErr != nil {
		return errResult("screenshot failed: %v", runErr)
	}
	return out
}

func (t *browserTool) waitFor(ctx context.Context, text, ref string, seconds int) agenttool.Result {
	if strings.TrimSpace(text) == "" && ref == "" {
		return errResult("wait_for requires one of text or ref")
	}
	d, clamped := clampWaitTimeout(seconds)
	suffix := ""
	if clamped {
		suffix = " (timeout clamped to 30s)"
	}

	// Resolve a ref target once up front; a stale ref is refused immediately.
	// refGen records the refs it was resolved against: the backend id names an
	// element only on that document, so if the refs are reset while polling (the
	// page loaded a new document, or another call navigated), the ref is stale.
	var targetBackend int64
	var refGen uint64
	if ref != "" {
		var staleRes *agenttool.Result
		if e := t.sess.doPage(ctx, shortTimeout, func(context.Context) error {
			entry, ok := t.sess.lookupRef(ref)
			if !ok {
				r := errResult("ref %s is stale; call read again", ref)
				staleRes = &r
				return nil
			}
			targetBackend = entry.backendNodeID
			refGen = t.sess.refGen
			return nil
		}); e != nil {
			return errResult("wait_for failed: %v", e)
		}
		if staleRes != nil {
			return *staleRes
		}
	}

	deadline := time.Now().Add(d)
	needle := strings.ToLower(text)
	for {
		var found, stale bool
		if e := t.sess.doPage(ctx, snapshotTimeout, func(c context.Context) error {
			// wait_for only checks PRESENCE (by name or backend node), so it does
			// not publish this poll's refs: the ref map the caller holds stays the
			// one its last read or find returned. Only the lines are inspected.
			if ref != "" && t.sess.refGen != refGen {
				stale = true
				return nil
			}
			lines, _, se := snapshot(c, &t.sess.numbering, 0, t.sess.snapValues())
			if se != nil {
				return se
			}
			for _, ln := range lines {
				if text != "" && strings.Contains(strings.ToLower(ln.name), needle) {
					found = true
					break
				}
				if ref != "" && ln.backendNodeID == targetBackend {
					found = true
					break
				}
			}
			return nil
		}); e != nil {
			return errResult("wait_for failed: %v", e)
		}
		if stale {
			return errResult("ref %s is stale (the page loaded a new document); call read again", ref)
		}
		if found {
			return okResult(fmt.Sprintf("found%s", suffix))
		}
		if time.Now().After(deadline) {
			return okResult(fmt.Sprintf("not found within %ds%s", int(d.Seconds()), suffix))
		}
		select {
		case <-ctx.Done():
			return errResult("wait_for cancelled: %v", ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// typeInto types text into the input a prior read's ref names. text may embed
// {{login.<host>.username|password|otp}} placeholders, which the credential
// filler substitutes IN PLACE, strictly inside this Execute — so the transcript
// (which records the model's raw args before dispatch) only ever sees the
// placeholder, never the resolved secret.
//
// The substitution is fail-closed on the three §3.5 rules: the placeholder host
// must be the host the page is actually on, must have a catalog entry in this
// toolbox's identity, and a password may only land in a type=password input. The
// password-input check reads the live element type via dom.DescribeNode BEFORE
// the filler runs, so a misdirected password never even Fetches.
//
// Refs are DELIBERATELY not dropped afterward (unlike click/submit): typing does
// not navigate, and a login flow fills a username, a password and then submits
// from one read — clearing refs after each type would force a re-read between
// fields. A type that DID rebuild the DOM is caught by the next op's stale-ref
// check.
//
// The tool result never echoes text (filled or not): it names the ref only, so a
// successful fill leaves no secret in the result, the transcript, or any log.
func (t *browserTool) typeInto(ctx context.Context, ref, text, callKey string) agenttool.Result {
	if ref == "" {
		return errResult("type requires a ref")
	}
	if text == "" {
		return errResult("type requires text")
	}

	// The host the page is actually on — the ONLY host a placeholder may name
	// (rule 1). Read before the ref resolve; empty (about:blank) fails rule 1.
	pageHost := t.sess.CurrentHost()
	// The host this call was authorized for. A type spans two critical
	// sections (the vault fetch runs between them), so it is checked in both.
	authorized, noted := t.sess.takeAuthorizedHost(callKey)

	// Resolve the ref to a backend node and read whether it is a password input,
	// in one browser round-trip.
	var backendNodeID int64
	var inputIsPassword bool
	var handled *agenttool.Result
	if runErr := t.sess.doPage(ctx, shortTimeout, func(c context.Context) error {
		if movedFrom(c, authorized, noted) {
			r := movedResult("type")
			handled = &r
			return nil
		}
		e, ok := t.sess.lookupRef(ref)
		if !ok {
			r := errResult("ref %s is stale; call read again", ref)
			handled = &r
			return nil
		}
		backendNodeID = e.backendNodeID
		var node *cdp.Node
		if ae := runAction(c, func(ac context.Context) error {
			var e2 error
			node, e2 = dom.DescribeNode().WithBackendNodeID(cdp.BackendNodeID(backendNodeID)).Do(ac)
			return e2
		}); ae != nil {
			return ae
		}
		inputIsPassword = isPasswordInput(node)
		return nil
	}); runErr != nil {
		return errResult("type failed: %v", runErr)
	}
	if handled != nil {
		return *handled
	}

	// Substitute placeholders. Runs OUTSIDE do() (no browser lock held across the
	// vault Fetch) and strictly inside Execute. filler is nil only if a tool was
	// hand-built without one; guard rather than panic.
	if t.filler == nil {
		return errResult("type failed: no credential filler is configured")
	}
	filled, kinds, ferr := t.filler.Fill(ctx, pageHost, inputIsPassword, text)
	if ferr != nil {
		// ferr carries only host/field names, never a credential value.
		return errResult("type failed: %v", ferr)
	}

	// Replace the field's contents with the (possibly substituted) text.
	// InsertText fires the page's input events, so onchange/oninput handlers run.
	// The page may have moved while the lock was released for the fill, so the
	// host and the ref are checked again before anything is inserted.
	if runErr := t.sess.doPage(ctx, shortTimeout, func(c context.Context) error {
		if movedFrom(c, authorized, noted) || hostInLock(c) != pageHost {
			r := movedResult("type")
			handled = &r
			return nil
		}
		if e, ok := t.sess.lookupRef(ref); !ok || e.backendNodeID != backendNodeID {
			r := errResult("ref %s is stale; call read again", ref)
			handled = &r
			return nil
		}
		// Record the field for C5's blanking pass IFF a credential is about to
		// land in it — under the browser lock and BEFORE the insert, so no other
		// browser operation (an approval screenshot taken for a concurrent tool
		// call of the same turn) can observe the credential in the field before
		// it is marked. A failed insert only over-redacts.
		if kinds.any() {
			if err := t.sess.markSecretField(c, backendNodeID); err != nil {
				return err
			}
		}
		return replaceFieldText(c, backendNodeID, filled)
	}); runErr != nil {
		return errResult("type failed: %v", runErr)
	}
	if handled != nil {
		return *handled
	}

	// A plain-text type (no placeholder) leaves nothing to blank, and is the
	// agent's own entry, which a snapshot may show back to it while the field
	// still holds exactly this text.
	if !kinds.any() {
		t.sess.markAgentTyped(backendNodeID, filled)
	}
	return okResult(fmt.Sprintf("typed into ref %s", ref))
}

// isPasswordInput reports whether node is an <input type="password">. Anything
// else (a text input, a textarea, a non-input element, or a nil node) is false,
// which fail-closes rule 3: a password placeholder is refused unless the target
// is unmistakably a password field.
func isPasswordInput(node *cdp.Node) bool {
	if node == nil || !strings.EqualFold(node.NodeName, "input") {
		return false
	}
	return strings.EqualFold(attrValue(node, "type"), "password")
}

// click dispatches a native click on the element a prior read's ref names,
// firing its onclick handler and any form submission a submit button triggers.
// The snapshot's refs are dropped afterward: a click may navigate or rebuild the
// DOM, so every ref it described must be re-minted by a fresh read.
func (t *browserTool) click(ctx context.Context, ref, callKey string) agenttool.Result {
	if ref == "" {
		return errResult("click requires a ref")
	}
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, shortTimeout, func(c context.Context) error {
		if authorized, noted := t.sess.takeAuthorizedHost(callKey); movedFrom(c, authorized, noted) {
			out = movedResult("click")
			return nil
		}
		e, ok := t.sess.lookupRef(ref)
		if !ok {
			out = errResult("ref %s is stale; call read again", ref)
			return nil
		}
		threw, err := callOnNode(c, e.backendNodeID, `function(){ this.click(); }`)
		if err != nil {
			return err
		}
		if threw {
			out = errResult("click on ref %s failed", ref)
			return nil
		}
		t.sess.clearRefs()
		out = okResult(fmt.Sprintf("clicked ref %s", ref))
		return nil
	})
	if runErr != nil {
		return errResult("click failed: %v", runErr)
	}
	return out
}

// press dispatches one key to the page. A single character types that character;
// a recognized named key (Enter, Tab, Escape, the arrows, …) presses that key.
// Anything else is refused rather than typed letter-by-letter — chromedp.KeyEvent
// would otherwise send "Enter" as five keystrokes. Refs are dropped afterward: a
// keypress (Enter submitting a form, say) may change the page.
func (t *browserTool) press(ctx context.Context, key, callKey string) agenttool.Result {
	if strings.TrimSpace(key) == "" {
		return errResult("press requires a key")
	}
	seq, ok := namedKeys[key]
	if !ok {
		if utf8.RuneCountInString(key) != 1 {
			return errResult("press: unknown key %q; use a single character or a named key "+
				"(Enter, Tab, Escape, Backspace, Delete, ArrowUp/Down/Left/Right, Home, End, PageUp, PageDown, Space)", key)
		}
		seq = key
	}
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, shortTimeout, func(c context.Context) error {
		// The keystroke lands on whatever page is showing, so it must be the
		// host the press was authorized for: read the page's host in this same
		// critical section and refuse if a redirect moved it.
		if authorized, noted := t.sess.takeAuthorizedHost(callKey); noted {
			if here := hostInLock(c); here != authorized {
				out = errResult("the page moved to another site after this key press was authorized, so it was not sent; read the page again")
				return nil
			}
		}
		if err := runAction(c, func(ac context.Context) error { return chromedp.KeyEvent(seq).Do(ac) }); err != nil {
			return err
		}
		t.sess.clearRefs()
		out = okResult(fmt.Sprintf("pressed %s", key))
		return nil
	})
	if runErr != nil {
		return errResult("press failed: %v", runErr)
	}
	return out
}

// selectOption sets a <select>'s value to the option whose value, label or text
// matches option, firing input + change so the page's handlers run. A ref that is
// not a <select>, or an option that matches nothing, is a tool error. Refs are
// dropped afterward since a change handler may rebuild the DOM.
func (t *browserTool) selectOption(ctx context.Context, ref, option, callKey string) agenttool.Result {
	if ref == "" {
		return errResult("select requires a ref")
	}
	if option == "" {
		return errResult("select requires an option")
	}
	// JSON-encode the option INTO the function body rather than passing it as a
	// call argument: a JSON string literal is also a valid JS string literal, so
	// this is injection-safe, and it sidesteps the CallArgument value encoding.
	optJSON, err := json.Marshal(option)
	if err != nil {
		return errResult("select: encode option: %v", err)
	}
	funcDecl := fmt.Sprintf(`function(){
  var want = %s;
  if (this.options === undefined || this.options === null) { throw new Error("not a select"); }
  for (var i = 0; i < this.options.length; i++) {
    var o = this.options[i];
    if (o.value === want || o.label === want || o.text === want) {
      this.value = o.value;
      this.dispatchEvent(new Event("input", {bubbles:true}));
      this.dispatchEvent(new Event("change", {bubbles:true}));
      return;
    }
  }
  throw new Error("no matching option");
}`, optJSON)
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, shortTimeout, func(c context.Context) error {
		if authorized, noted := t.sess.takeAuthorizedHost(callKey); movedFrom(c, authorized, noted) {
			out = movedResult("select")
			return nil
		}
		e, ok := t.sess.lookupRef(ref)
		if !ok {
			out = errResult("ref %s is stale; call read again", ref)
			return nil
		}
		threw, err := callOnNode(c, e.backendNodeID, funcDecl)
		if err != nil {
			return err
		}
		if threw {
			out = errResult("select failed: ref %s is not a <select>, or has no option matching %q", ref, option)
			return nil
		}
		// No agent-typed mark: a select is not editable, so its value is one of
		// the page's own fixed options and a snapshot shows it however it was
		// chosen.
		t.sess.clearRefs()
		out = okResult(fmt.Sprintf("selected %q on ref %s", option, ref))
		return nil
	})
	if runErr != nil {
		return errResult("select failed: %v", runErr)
	}
	return out
}

// submit submits the form the ref belongs to (its own form, or the nearest
// enclosing one), via requestSubmit so the form's submit handler and validation
// run. A ref outside any form is a tool error. Refs are dropped afterward: a
// submit usually navigates. It deliberately does NOT touch the blanked set: a
// submit is not a reliable "the fields are gone" signal — an SPA onsubmit can
// pushState a new route while keeping the password input mounted, and neither a
// URL change nor AX-tree absence distinguishes that from a real navigation. The
// blanked set therefore clears only on a genuine document replacement
// (navigate/back/follow). After a submit that really did navigate, the old
// fields are gone and nothing redacts them on the new page; the stale blanked
// ids just linger harmlessly (at worst over-refusing screenshot) until the next
// navigation clears them (see Session.clearBlanked).
func (t *browserTool) submit(ctx context.Context, ref, callKey string) agenttool.Result {
	if ref == "" {
		return errResult("submit requires a ref")
	}
	const funcDecl = `function(){
  var f = this.form || (this.closest ? this.closest("form") : null);
  if (!f) { throw new Error("not in a form"); }
  if (f.requestSubmit) { f.requestSubmit(); } else { f.submit(); }
}`
	var out agenttool.Result
	runErr := t.sess.doPage(ctx, navigateTimeout, func(c context.Context) error {
		if authorized, noted := t.sess.takeAuthorizedHost(callKey); movedFrom(c, authorized, noted) {
			out = movedResult("submit")
			return nil
		}
		e, ok := t.sess.lookupRef(ref)
		if !ok {
			out = errResult("ref %s is stale; call read again", ref)
			return nil
		}
		threw, err := callOnNode(c, e.backendNodeID, funcDecl)
		if err != nil {
			return err
		}
		if threw {
			out = errResult("submit failed: ref %s is not inside a form", ref)
			return nil
		}
		t.sess.clearRefs()
		out = okResult(fmt.Sprintf("submitted the form containing ref %s", ref))
		return nil
	})
	if runErr != nil {
		return errResult("submit failed: %v", runErr)
	}
	return out
}

// selectFieldContentsJS selects everything an input, textarea or editable
// element already holds, so the InsertText that follows replaces it.
const selectFieldContentsJS = `function(){
  if (typeof this.select === "function") { this.select(); return; }
  if (this.isContentEditable) {
    var r = document.createRange();
    r.selectNodeContents(this);
    var s = window.getSelection();
    s.removeAllRanges();
    s.addRange(r);
  }
}`

// replaceFieldText focuses the element and REPLACES its contents with text.
// InsertText alone inserts at the caret, so a field holding a value the page
// restored (from cookies, localStorage, a remembered login) would end up
// holding that value plus the new text. That is wrong for a fill, and it leaks:
// a field the agent typed into is shown back to it (markAgentTyped), so the
// restored value it never typed would reach the model in the next read. Must be
// called from within Session.do.
func replaceFieldText(c context.Context, backendNodeID int64, text string) error {
	if err := runAction(c, func(ac context.Context) error {
		return dom.Focus().WithBackendNodeID(cdp.BackendNodeID(backendNodeID)).Do(ac)
	}); err != nil {
		return err
	}
	threw, err := callOnNode(c, backendNodeID, selectFieldContentsJS)
	if err != nil {
		return err
	}
	if threw {
		return fmt.Errorf("could not select the field's existing contents to replace them")
	}
	return runAction(c, func(ac context.Context) error {
		return input.InsertText(text).Do(ac)
	})
}

// callOnNode resolves a prior snapshot's backend node to a live JS handle and
// invokes funcDecl (a `function(){…}` declaration) on it with the element as
// `this`. It reports whether the function THREW (which the caller renders as a
// tool error), separately from a transport error (a real CDP fault, surfaced as
// a Go error). The remote handle is released so repeated acting calls do not leak
// objects. Must be called from within Session.do (ctx bound to the browser tab).
func callOnNode(ctx context.Context, backendNodeID int64, funcDecl string) (threw bool, err error) {
	var obj *runtime.RemoteObject
	if e := runAction(ctx, func(ac context.Context) error {
		var e2 error
		obj, e2 = dom.ResolveNode().WithBackendNodeID(cdp.BackendNodeID(backendNodeID)).Do(ac)
		return e2
	}); e != nil {
		return false, e
	}
	if obj == nil || obj.ObjectID == "" {
		return false, fmt.Errorf("element is no longer attached to the page")
	}
	defer func() {
		_ = runAction(ctx, func(ac context.Context) error {
			return runtime.ReleaseObject(obj.ObjectID).Do(ac)
		})
	}()
	var exc *runtime.ExceptionDetails
	if e := runAction(ctx, func(ac context.Context) error {
		_, ed, e2 := runtime.CallFunctionOn(funcDecl).WithObjectID(obj.ObjectID).Do(ac)
		exc = ed
		return e2
	}); e != nil {
		return false, e
	}
	return exc != nil, nil
}

// loginsPerPage bounds query_logins pagination. A fixed entry count rather
// than read's byte budget, since catalog entries are short and uniform in
// shape, unlike an accessibility outline.
const loginsPerPage = 20

// queryLoginsEntry is one catalog entry's query_logins-facing projection:
// {hosts, label} and NOTHING else about the login (spec §3.2) — never the
// catalog's opaque ID, which BrowserLoginRef's own doc comment says callers
// must not parse or infer structure from, and which no downstream consumer
// needs: the credential filler (Phase C Task C4) resolves a stored login by
// HOST (`{{login.<host>.*}}`), never by this id.
type queryLoginsEntry struct {
	Hosts []string `json:"hosts"`
	Label string   `json:"label,omitempty"`
}

// queryLogins lists the bound identity's catalog entries matching filter
// (case-insensitive substring over each entry's hosts and label), paginated,
// and — independently, when host is non-empty — answers whether that
// hostname is within the toolbox's egress policy. Both reuse exactly the
// data query_logins was offered because of: t.catalog (Phase B status) and
// t.decide (browserpolicy.Decide over the same EffectiveSites the gate
// itself enforces against), so this answer can never disagree with what a
// navigate call to that host would actually do.
func (t *browserTool) queryLogins(filter, host string, pageNum int) agenttool.Result {
	var lines []string
	if host != "" {
		dec := t.decide(host)
		if dec.Allowed {
			lines = append(lines, fmt.Sprintf("host %s is allowed by this toolbox's policy", host))
		} else {
			lines = append(lines, fmt.Sprintf("host %s is NOT allowed by this toolbox's policy (rule: %s)", host, dec.Rule))
		}
	}

	needle := strings.ToLower(strings.TrimSpace(filter))
	matched := make([]queryLoginsEntry, 0, len(t.catalog))
	for _, c := range t.catalog {
		if needle != "" && !loginMatches(c, needle) {
			continue
		}
		hosts := make([]string, 0, len(c.Hosts))
		for _, h := range c.Hosts {
			hosts = append(hosts, h.Host)
		}
		matched = append(matched, queryLoginsEntry{Hosts: hosts, Label: c.Label})
	}

	totalPages := (len(matched) + loginsPerPage - 1) / loginsPerPage
	if totalPages == 0 {
		totalPages = 1
	}
	p := pageNum
	if p <= 0 {
		p = 1
	}
	if p > totalPages {
		return errResult("page %d is out of range", p)
	}
	start := (p - 1) * loginsPerPage
	end := start + loginsPerPage
	if end > len(matched) {
		end = len(matched)
	}

	page, err := json.Marshal(matched[start:end])
	if err != nil {
		return errResult("query_logins: marshal result: %v", err)
	}
	lines = append(lines, fmt.Sprintf("%s\n\npage %d of %d", string(page), p, totalPages))
	return okResult(strings.Join(lines, "\n\n"))
}

// loginMatches reports whether needle (already lowercased) is a substring of
// c's label or any of its hosts, case-insensitively.
func loginMatches(c spiceboxv1alpha1.BrowserLoginRef, needle string) bool {
	if strings.Contains(strings.ToLower(c.Label), needle) {
		return true
	}
	for _, h := range c.Hosts {
		if strings.Contains(strings.ToLower(h.Host), needle) {
			return true
		}
	}
	return false
}

// clampWaitTimeout clamps a requested wait to [1,30]s. An unset (0) value
// defaults to the 30s maximum and is NOT reported as clamped; anything outside
// the range is clamped and reported so the result can note it.
func clampWaitTimeout(seconds int) (time.Duration, bool) {
	if seconds == 0 {
		return waitDefaultTimeout, false
	}
	d := time.Duration(seconds) * time.Second
	switch {
	case d > waitMaxTimeout:
		return waitMaxTimeout, true
	case d < waitMinTimeout:
		return waitMinTimeout, true
	default:
		return d, false
	}
}

// paginate splits s into pages no larger than limit bytes. Lines are kept
// whole when they fit; a line longer than limit is hard-split on rune
// boundaries, so no page ever exceeds limit. Always returns at least one page.
func paginate(s string, limit int) []string {
	if s == "" {
		return []string{""}
	}
	var pages []string
	var cur strings.Builder
	add := func(ln string) {
		if cur.Len() > 0 && cur.Len()+len(ln)+1 > limit {
			pages = append(pages, cur.String())
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteByte('\n')
		}
		cur.WriteString(ln)
	}
	for _, ln := range strings.Split(s, "\n") {
		for len(ln) > limit {
			cut := limit
			for cut > 0 && !utf8.RuneStart(ln[cut]) {
				cut--
			}
			if cut == 0 {
				// limit is smaller than one rune; never emit an empty chunk.
				_, cut = utf8.DecodeRuneInString(ln)
			}
			add(ln[:cut])
			ln = ln[cut:]
		}
		add(ln)
	}
	if cur.Len() > 0 {
		pages = append(pages, cur.String())
	}
	if len(pages) == 0 {
		return []string{""}
	}
	return pages
}

// isProxyDenial reports whether a Chrome navigation errorText is a gate/proxy
// refusal (a CONNECT the gate denied, or a proxy error), as opposed to an
// ordinary load failure. A gate Chrome could not connect to at all refused
// nothing, so it is not one (see isProxyUnreachable).
func isProxyDenial(errText string) bool {
	if isProxyUnreachable(errText) {
		return false
	}
	return strings.Contains(errText, "ERR_TUNNEL_CONNECTION_FAILED") || strings.Contains(errText, "ERR_PROXY")
}

// isProxyUnreachable reports whether a Chrome navigation errorText says the
// connection to the egress gate itself failed: the gate is down or not
// listening where Chrome was told to find it. That is an infrastructure fault,
// and reporting it as a policy refusal names a rule that never fired.
func isProxyUnreachable(errText string) bool {
	return strings.Contains(errText, "ERR_PROXY_CONNECTION_FAILED")
}

// resolveHref resolves a possibly-relative href against the current page URL.
func resolveHref(base, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	b, err := url.Parse(base)
	if err != nil {
		return href
	}
	r, err := url.Parse(href)
	if err != nil {
		return href
	}
	return b.ResolveReference(r).String()
}

// hostOf returns the hostname of a URL, or "" if it cannot be parsed.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// attrValue reads an element attribute from a DOM node's flat [name,value,…]
// attribute array; "" if the node is nil or the attribute is absent.
func attrValue(node *cdp.Node, name string) string {
	if node == nil {
		return ""
	}
	for i := 0; i+1 < len(node.Attributes); i += 2 {
		if node.Attributes[i] == name {
			return node.Attributes[i+1]
		}
	}
	return ""
}

// clipFromBox converts a DOM content box quad into a screenshot clip viewport.
func clipFromBox(box *dom.BoxModel) *page.Viewport {
	if box == nil || len(box.Content) < 8 {
		return &page.Viewport{Scale: 1}
	}
	q := box.Content
	minX, minY := q[0], q[1]
	maxX, maxY := q[0], q[1]
	for i := 0; i+1 < len(q); i += 2 {
		minX, maxX = min(minX, q[i]), max(maxX, q[i])
		minY, maxY = min(minY, q[i+1]), max(maxY, q[i+1])
	}
	return &page.Viewport{X: minX, Y: minY, Width: maxX - minX, Height: maxY - minY, Scale: 1}
}

func errResult(format string, a ...any) agenttool.Result {
	return agenttool.Result{Content: fmt.Sprintf(format, a...), IsError: true}
}

func okResult(content string) agenttool.Result {
	return agenttool.Result{Content: content}
}

// navigateBack goes one entry back in the tab's history and waits until the
// page has landed. chromedp.NavigateBack waits for a fresh document's load
// event, and a page restored from the back-forward cache never fires one: the
// browser keeps the old document alive and shows it again. Chrome may cache
// even a no-store page, so without this a back to such a page would wait out
// the whole navigate timeout and report a failure for a navigation that
// succeeded. A restore is recognized by its frameNavigated event on the main
// frame, which ends the wait as a success.
func navigateBack(c context.Context) error {
	nctx, cancel := context.WithCancel(c)
	defer cancel()
	var restored atomic.Bool
	chromedp.ListenTarget(nctx, func(ev any) {
		e, ok := ev.(*page.EventFrameNavigated)
		if ok && e.Frame != nil && e.Frame.ParentID == "" && e.Type == page.NavigationTypeBackForwardCacheRestore {
			restored.Store(true)
			cancel()
		}
	})
	err := runAction(nctx, func(ac context.Context) error { return chromedp.NavigateBack().Do(ac) })
	if err != nil && restored.Load() && c.Err() == nil {
		return nil
	}
	return err
}

// runAction runs a single cdproto action against the chromedp-bound context.
func runAction(ctx context.Context, fn func(context.Context) error) error {
	return chromedp.Run(ctx, chromedp.ActionFunc(fn))
}

// callKey is the identity of one call's arguments, for matching the host
// NamedArgs noted at authorization to the call that later lands. Both sides
// pass the envelope-reduced map (the hook unwraps before NamedArgs, Execute
// unwraps before computing this), so an enveloped call keys identically on
// both. The op is part of the key: a press and a code with equal arguments are
// different calls.
func callKey(op string, args map[string]any) string {
	cp := make(map[string]any, len(args))
	for k, v := range args {
		if k != hostArgKey {
			cp[k] = v
		}
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return op
	}
	return op + "\x00" + string(b)
}

// hostInLock reads the page's canonical host for a caller already holding the
// session lock; "" when it cannot be read.
func hostInLock(c context.Context) string {
	var loc string
	if err := runAction(c, func(ac context.Context) error { return chromedp.Location(&loc).Do(ac) }); err != nil {
		return ""
	}
	u, err := url.Parse(loc)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	h, err := browserpolicy.CanonicalHost(u.Hostname())
	if err != nil {
		return ""
	}
	return h
}
