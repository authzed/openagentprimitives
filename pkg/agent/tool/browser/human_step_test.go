package browser

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
)

// fakeHumanStep records what request_human_step asked and returns a scripted
// outcome, with no runner/host/orchestrator involved.
type fakeHumanStep struct {
	confirmCalls  int
	confirmPrompt string
	outcome       HumanStepOutcome
	confirmErr    error

	codeCalls   int
	codePrompt  string
	codeOutcome HumanStepCodeOutcome
	codeErr     error
	codeHost    string

	captchaCalls  int
	captchaPrompt string
	captchaErr    error
}

func (f *fakeHumanStep) Confirm(_ context.Context, prompt string, _ BrowserScreenshotCapturer) (HumanStepOutcome, error) {
	f.confirmCalls++
	f.confirmPrompt = prompt
	return f.outcome, f.confirmErr
}

func (f *fakeHumanStep) RequestCode(_ context.Context, prompt, host string, _ BrowserScreenshotCapturer) (HumanStepCodeOutcome, error) {
	f.codeHost = host
	f.codeCalls++
	f.codePrompt = prompt
	return f.codeOutcome, f.codeErr
}

func (f *fakeHumanStep) Captcha(_ context.Context, prompt string) error {
	f.captchaCalls++
	f.captchaPrompt = prompt
	return f.captchaErr
}

func humanStepTool(hs HumanStepRequester) *browserTool {
	return &browserTool{op: requestHumanStepOp, humanStep: hs, offerCode: true}
}

// TestRequestHumanStepCode_NotOfferedIsRefused: on a session whose channel
// cannot collect a typed code, kind="code" is absent from the schema, and a
// call that asks for it anyway is refused before any card is posted.
func TestRequestHumanStepCode_NotOfferedIsRefused(t *testing.T) {
	tools, err := Synthesize(spiceboxv1alpha1.ResolvedBrowserToolbox{
		Name: "web", Ref: "web",
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{Interaction: "act"},
	}, "http://127.0.0.1:1", "tok", false, nil, &fakeHumanStep{}, nil, false)
	require.NoError(t, err)
	var hsTool *browserTool
	for _, tl := range tools {
		if bt := tl.(*browserTool); bt.op == requestHumanStepOp {
			hsTool = bt
		}
	}
	require.NotNil(t, hsTool, "request_human_step is offered in act mode")
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(hsTool.InputSchema(), &schema))
	assert.Equal(t, []string{"confirm"}, schema.Properties["kind"].Enum, "kind=code is not offered")
	assert.NotContains(t, schema.Properties, "ref", "no code means no field to type it into")
	assert.NotContains(t, hsTool.Description(), `kind="code"`)

	hs := &fakeHumanStep{}
	hsTool.humanStep = hs
	res := runHumanStep(t, hsTool, map[string]any{"kind": "code", "prompt": "enter the code", "ref": "e3"})
	assert.True(t, res.isError)
	assert.Contains(t, res.content, `kind="code" is not available`)
	assert.Equal(t, 0, hs.codeCalls, "a refused kind must not block a person")
}

func runHumanStep(t *testing.T, bt *browserTool, args map[string]any) agentResult {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	res, err := bt.Execute(context.Background(), raw, nil)
	require.NoError(t, err, "Execute must never return a Go error for a tool-level outcome")
	return agentResult{content: res.Content, isError: res.IsError}
}

type agentResult struct {
	content string
	isError bool
}

// TestRequestHumanStepPermissionIsStateless proves request_human_step's BASE
// permission is not web_host-gated: a confirm or a CAPTCHA notice reaches no
// page state, and its authorization is the human card it posts. The one call
// that types into the page, kind="code", answers through PermissionForCall
// (TestRequestHumanStepCodeIsAuthorizedLikeAnActingOp).
func TestRequestHumanStepPermissionIsStateless(t *testing.T) {
	p := humanStepTool(nil).Permission()
	assert.Equal(t, authz.Stateless, p.StateImpact,
		"a confirm or notice reaches no page state; the human card IS the gate")
	assert.Nil(t, p.Check, "no web_host slot check on the base permission")
}

// TestRequestHumanStepCodeIsAuthorizedLikeAnActingOp: kind="code" types a
// person's login code into the page the model chose, so that one call is
// authorized like type — External on web_host#act for the page host NamedArgs
// surfaces — while every other kind keeps the Stateless base permission.
func TestRequestHumanStepCodeIsAuthorizedLikeAnActingOp(t *testing.T) {
	bt := &browserTool{op: requestHumanStepOp, sess: &Session{currentHost: func() string { return "app.example.com" }}}

	codeArgs := map[string]any{"kind": "code", "prompt": "enter the code", "ref": "e3"}
	p, ok := bt.PermissionForCall(codeArgs)
	require.True(t, ok, "a code call must answer for itself")
	assert.Equal(t, actingTool("type", "app.example.com").Permission(), p,
		"a code call must be authorized exactly like type")

	named, ok := bt.NamedArgs(codeArgs)
	require.True(t, ok)
	id, err := authz.ResolveResourceID(*p.Check, named)
	require.NoError(t, err)
	assert.Equal(t, "app=2Eexample=2Ecom", id, "the check resolves to the live page host")

	for _, kind := range []string{"confirm", "captcha", ""} {
		_, ok := bt.PermissionForCall(map[string]any{"kind": kind, "prompt": "p"})
		assert.False(t, ok, "kind %q falls back to the Stateless base permission", kind)
	}
	_, ok = actingTool("type", "app.example.com").PermissionForCall(codeArgs)
	assert.False(t, ok, "only request_human_step answers per call")
}

// TestRequestHumanStepCodeEnvelopedRunsWhatWasAuthorized: the authorization
// hook reduces {"operation_id":…,"args":{…}} to its inner map before resolving
// the permission. Execute must read the same map, or an enveloped call whose
// inner args are empty is authorized as a kind-less (Stateless) call and then
// executed as kind="code" from the outer object, typing a code with no
// web_host check at all.
func TestRequestHumanStepCodeEnvelopedRunsWhatWasAuthorized(t *testing.T) {
	hs := &fakeHumanStep{codeOutcome: HumanStepCodeOutcome{Approved: true, Code: "123456"}}
	bt := humanStepTool(hs)
	outer := map[string]any{"operation_id": "op-1", "args": map[string]any{}, "kind": "code", "prompt": "enter the code", "ref": "e3"}

	_, ok := bt.PermissionForCall(agenttool.UnwrapArgsEnvelope(outer))
	require.False(t, ok, "precondition: the hook sees no kind, so it applies the Stateless base permission")

	res := runHumanStep(t, bt, outer)
	assert.True(t, res.isError, "the call executes on the inner (empty) args the hook authorized: %s", res.content)
	assert.Equal(t, 0, hs.codeCalls, "no person is asked for a code the check never authorized")
}

// TestRequestHumanStepCodeMisspelledKindRunsWhatWasAuthorized: the gate reads
// "kind" exactly, while a struct decode matches keys case-insensitively. A call
// spelled {"Kind":"code"} is authorized as a kind-less (Stateless) call, so it
// must also run as one: no person is asked for a code, and nothing is typed.
func TestRequestHumanStepCodeMisspelledKindRunsWhatWasAuthorized(t *testing.T) {
	hs := &fakeHumanStep{codeOutcome: HumanStepCodeOutcome{Approved: true, Code: "123456"}}
	bt := humanStepTool(hs)
	args := map[string]any{"Kind": "code", "prompt": "enter the code", "ref": "e3"}

	_, ok := bt.PermissionForCall(args)
	require.False(t, ok, "precondition: the gate sees no kind, so it applies the Stateless base permission")

	res := runHumanStep(t, bt, args)
	assert.True(t, res.isError, "the call runs as the kind-less call the gate authorized: %s", res.content)
	assert.Equal(t, 0, hs.codeCalls, "no person is asked for a code the check never authorized")
}

// TestRequestHumanStepConfirm maps each confirm outcome to the tool result. The
// approve result is a STATUS only (success, no secret); deny and timeout are
// fail-closed error results — a timeout never silently succeeds.
func TestRequestHumanStepConfirm(t *testing.T) {
	cases := []struct {
		name         string
		outcome      HumanStepOutcome
		wantIsError  bool
		wantContains string
	}{
		{name: "approved → success status", outcome: HumanStepOutcome{Approved: true}, wantIsError: false, wantContains: "confirmed"},
		{name: "denied → fail-closed", outcome: HumanStepOutcome{Denied: true}, wantIsError: true, wantContains: "declined"},
		{name: "timed out → fail-closed (not a silent success)", outcome: HumanStepOutcome{TimedOut: true}, wantIsError: true, wantContains: "timed out"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hs := &fakeHumanStep{outcome: tc.outcome}
			bt := humanStepTool(hs)
			res := runHumanStep(t, bt, map[string]any{"kind": "confirm", "prompt": "approve the push on your phone"})

			assert.Equal(t, 1, hs.confirmCalls, "confirm must block through the requester exactly once")
			assert.Equal(t, 0, hs.captchaCalls, "confirm must not surface a captcha notice")
			assert.Equal(t, "approve the push on your phone", hs.confirmPrompt)
			assert.Equal(t, tc.wantIsError, res.isError)
			assert.Contains(t, res.content, tc.wantContains)
		})
	}
}

// TestRequestHumanStepCaptcha proves the no-kind path surfaces a notice and
// reports that human intervention is needed (fail: it never blocks on a decision).
func TestRequestHumanStepCaptcha(t *testing.T) {
	for _, kind := range []string{"", "captcha"} {
		t.Run("kind="+kind, func(t *testing.T) {
			hs := &fakeHumanStep{}
			bt := humanStepTool(hs)
			args := map[string]any{"prompt": "a reCAPTCHA is blocking the page"}
			if kind != "" {
				args["kind"] = kind
			}
			res := runHumanStep(t, bt, args)

			assert.Equal(t, 1, hs.captchaCalls, "a captcha must surface the notice exactly once")
			assert.Equal(t, 0, hs.confirmCalls, "a captcha must not block on a decision")
			assert.Equal(t, "a reCAPTCHA is blocking the page", hs.captchaPrompt)
			assert.True(t, res.isError, "a captcha the agent cannot solve is an error result")
			assert.Contains(t, res.content, "person", "the result must say a person is needed")
		})
	}
}

// TestRequestHumanStepCode_RefRequired proves kind=code refuses up front without a
// ref — the code has to be typed somewhere, so a missing ref fails BEFORE a human
// is ever asked (no RequestCode call).
func TestRequestHumanStepCode_RefRequired(t *testing.T) {
	hs := &fakeHumanStep{}
	bt := humanStepTool(hs)
	res := runHumanStep(t, bt, map[string]any{"kind": "code", "prompt": "enter the emailed code"})

	assert.True(t, res.isError)
	assert.Contains(t, res.content, "ref")
	assert.Equal(t, 0, hs.codeCalls, "a missing ref must fail before blocking a human")
}

// TestRequestHumanStepCode_OutcomeMapping maps each RequestCode outcome to the
// tool result. Approve with a code is a STATUS only (and the code never appears in
// the result); deny and timeout are fail-closed errors; an approve with no code
// fails closed rather than typing nothing and claiming success. The actual
// type-into-ref needs Chrome and is covered by the fill-fixture round-trip below;
// here humanStep is set but sess is nil, so the approve+code case would nil-panic
// on the type — which is itself the proof the request is refused for the right
// reasons BEFORE the type on every non-approve path. The approve+code result path
// is asserted in TestRequestHumanStepCode_RoundTripNoLeak (Chrome).
func TestRequestHumanStepCode_OutcomeMapping(t *testing.T) {
	cases := []struct {
		name         string
		outcome      HumanStepCodeOutcome
		wantIsError  bool
		wantContains string
	}{
		{name: "denied → fail-closed", outcome: HumanStepCodeOutcome{Denied: true}, wantIsError: true, wantContains: "declined"},
		{name: "timed out → fail-closed (not a silent success)", outcome: HumanStepCodeOutcome{TimedOut: true}, wantIsError: true, wantContains: "timed out"},
		{name: "approved but no code → fail-closed", outcome: HumanStepCodeOutcome{Approved: true, Code: ""}, wantIsError: true, wantContains: "no code"},
		// The restart case: the person answered, the code was delivered once to
		// a runner that is gone, and nothing kept it. The step fails and tells
		// the agent how to proceed; it must not read as "no code was given".
		{name: "approved, code lost in delivery → fail-closed, ask again", outcome: HumanStepCodeOutcome{Approved: true, CodeLost: true}, wantIsError: true, wantContains: "Call request_human_step again to ask for a new code"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hs := &fakeHumanStep{codeOutcome: tc.outcome}
			bt := humanStepTool(hs)
			res := runHumanStep(t, bt, map[string]any{"kind": "code", "prompt": "enter the emailed code", "ref": "e3"})

			assert.Equal(t, 1, hs.codeCalls, "code must block through the requester exactly once")
			assert.Equal(t, 0, hs.confirmCalls, "code must not use the confirm path")
			assert.Equal(t, "enter the emailed code", hs.codePrompt)
			assert.Equal(t, tc.wantIsError, res.isError)
			assert.Contains(t, res.content, tc.wantContains)
		})
	}
}

// TestRequestHumanStepValidation covers the local guards: empty prompt, a nil
// requester, and an unknown kind all fail as tool-level errors without panicking.
func TestRequestHumanStepValidation(t *testing.T) {
	t.Run("empty prompt is refused", func(t *testing.T) {
		res := runHumanStep(t, humanStepTool(&fakeHumanStep{}), map[string]any{"kind": "confirm"})
		assert.True(t, res.isError)
		assert.Contains(t, res.content, "prompt")
	})
	t.Run("nil requester fails loud, not nil-panic", func(t *testing.T) {
		res := runHumanStep(t, humanStepTool(nil), map[string]any{"kind": "confirm", "prompt": "approve the push"})
		assert.True(t, res.isError)
		assert.Contains(t, res.content, "unavailable")
	})
	t.Run("unknown kind is refused", func(t *testing.T) {
		hs := &fakeHumanStep{}
		res := runHumanStep(t, humanStepTool(hs), map[string]any{"kind": "banana", "prompt": "do a thing"})
		assert.True(t, res.isError)
		assert.Contains(t, res.content, "unknown kind")
		assert.Equal(t, 0, hs.confirmCalls)
		assert.Equal(t, 0, hs.captchaCalls)
	})
}
