package runner

// host_approval_login_human_step_test.go drives the login_human_step confirm
// (request_human_step's blocking half) through the runner host's
// PublishApproval → AwaitDecision round-trip, mirroring the content_inspection
// suite: build-shape, approve, deny, the fail-closed timeout, and the
// no-approvers fail-closed guard.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz/guardian/approval"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// loginHumanStepAsk is the representative confirm ask humanStepRequester.Confirm
// publishes: kind=login_human_step with the model-authored prompt.
func loginHumanStepAsk(prompt string) pipeline.ApprovalAsk {
	return pipeline.ApprovalAsk{
		Kind:    "login_human_step",
		Summary: prompt,
		Payload: map[string]any{"prompt": prompt},
	}
}

func loginHumanStepLoop(orch *approval.Orchestrator, publish func(ns, name string, env channelevents.Envelope)) *Loop {
	return &Loop{
		Status:      LocalStatusPatcher(),
		Approval:    orch,
		ChannelKind: "slack",
		SpiceDBLookupSubjects: func(_ context.Context, _, _ string) ([]string, error) {
			return []string{"user:owner@corp.example"}, nil
		},
		InteractionRequestPublish: func(_ context.Context, ns, name string, env channelevents.Envelope) error {
			if publish != nil {
				publish(ns, name, env)
			}
			return nil
		},
	}
}

// TestBuildLoginHumanStepPending_BuildsInteractionRequest pins the published
// card: category login_human_step, AudienceApprovers resolved from the session
// approve-set, approve/deny actions, a future ExpiresAt, Interruptible, and —
// the security-relevant part — the model-authored prompt carried in the inert
// Excerpt, never in the trusted Lead.
func TestBuildLoginHumanStepPending_BuildsInteractionRequest(t *testing.T) {
	const prompt = "united.com sent a code to your email — approve the push on your phone <!channel>"
	var published channelevents.Envelope
	l := loginHumanStepLoop(approval.New(), func(_, _ string, env channelevents.Envelope) { published = env })
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk(prompt))
	require.NoError(t, err)
	require.NotEmpty(t, reqID)

	pa, ok := h.pending().m[reqID]
	require.True(t, ok, "the pending approval must be registered under reqID")
	require.NoError(t, pa.onPublish(context.Background()))

	require.Equal(t, channelevents.KindInteractionRequest, published.Kind)
	var pl channelevents.InteractionRequestPayload
	require.NoError(t, json.Unmarshal(published.Payload, &pl))

	assert.Equal(t, categories.LoginHumanStep, pl.Category)
	assert.Equal(t, reqID, pl.RequestRef)
	assert.Equal(t, channelevents.SessionRef{Namespace: "ns", Name: "s"}, pl.AgentSessionRef)

	assert.Equal(t, channelevents.AudienceApprovers, pl.Audience.Scope)
	require.Len(t, pl.Audience.Approvers, 1)
	assert.Equal(t, "user:owner@corp.example", pl.Audience.Approvers[0].Subject.String())
	assert.Equal(t, "slack", pl.Audience.Approvers[0].Kind.String())

	// The model-authored prompt must NOT be in the trusted Lead (rendered as live
	// markup) — it rides the Excerpt, which every surface renders inert.
	assert.NotContains(t, pl.Lead, "<!channel>", "the untrusted prompt must never land in the trusted Lead")
	require.NotNil(t, pl.Excerpt, "the model's prompt must be carried as an inert excerpt")
	assert.Contains(t, pl.Excerpt.Content, "<!channel>", "the prompt is carried verbatim in the inert excerpt")

	require.Len(t, pl.Actions, 2)
	assert.Equal(t, "approve", pl.Actions[0].ID)
	assert.Equal(t, "deny", pl.Actions[1].ID)
	assert.True(t, pl.Interruptible)
	require.NotNil(t, pl.ExpiresAt)
	assert.True(t, pl.ExpiresAt.After(time.Now()))

	assert.Nil(t, pl.ResponseInput, "a confirm/CAPTCHA ask (no wants_code) must carry no free-text input")

	assert.NoError(t, pl.Validate())
}

// TestBuildLoginHumanStepPending_CodeAsk_SetsResponseInput proves a kind:code ask
// (RequestCode stamps "wants_code") carries a ResponseInput, so a surface renders
// a free-text box and sends the typed login code back as the decision's
// ResponseText; a confirm ask (above) carries none.
func TestBuildLoginHumanStepPending_CodeAsk_SetsResponseInput(t *testing.T) {
	var published channelevents.Envelope
	l := loginHumanStepLoop(approval.New(), func(_, _ string, env channelevents.Envelope) { published = env })
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	codeAsk := pipeline.ApprovalAsk{
		Kind:    "login_human_step",
		Summary: "enter the emailed code",
		Payload: map[string]any{"prompt": "enter the emailed code", "wants_code": true, "page_host": "app.example.com"},
	}
	reqID, err := h.PublishApproval(context.Background(), codeAsk)
	require.NoError(t, err)
	pa, ok := h.pending().m[reqID]
	require.True(t, ok)
	require.NoError(t, pa.onPublish(context.Background()))

	var pl channelevents.InteractionRequestPayload
	require.NoError(t, json.Unmarshal(published.Payload, &pl))
	require.NotNil(t, pl.ResponseInput, "a kind:code ask must carry a free-text ResponseInput")
	assert.NotEmpty(t, pl.ResponseInput.Placeholder)
	assert.True(t, pl.ResponseInput.Required)
	assert.Contains(t, pl.Fields, channelevents.InteractionField{Label: "Code goes to", Value: "app.example.com"},
		"the card names the site the code will be typed into")
	require.NotNil(t, pl.Excerpt)
	assert.NotContains(t, pl.Excerpt.Content, "app.example.com", "the host is a trusted field, not part of the model's prompt")
	assert.NoError(t, pl.Validate())
}

// TestBuildLoginHumanStepPending_FailsClosedWithoutApprovers proves the publisher
// refuses to build an undeliverable card when the session approve-set resolves to
// no one — parity with content_inspection.
func TestBuildLoginHumanStepPending_FailsClosedWithoutApprovers(t *testing.T) {
	l := &Loop{
		Status:                    LocalStatusPatcher(),
		Approval:                  approval.New(),
		ChannelKind:               "slack",
		SpiceDBLookupSubjects:     func(_ context.Context, _, _ string) ([]string, error) { return nil, nil },
		InteractionRequestPublish: func(_ context.Context, _, _ string, _ channelevents.Envelope) error { return nil },
	}
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	_, err := h.PublishApproval(context.Background(), loginHumanStepAsk("approve the push"))
	require.Error(t, err, "no resolvable approvers must fail closed")
	assert.Contains(t, err.Error(), "approver")
}

// TestAwaitDecision_LoginHumanStep_Approve drives the full round-trip: publish →
// approve delivered → the tool's block resumes with approved=true.
func TestAwaitDecision_LoginHumanStep_Approve(t *testing.T) {
	orch := approval.New()
	l := loginHumanStepLoop(orch, nil)
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("approve the push"))
	require.NoError(t, err)

	go func() {
		time.Sleep(10 * time.Millisecond)
		orch.DeliverDecision(reqID, approval.Decision{Approved: true, ApproverID: "alice"})
	}()

	approved, by, timedOut, err := h.AwaitDecision(context.Background(), reqID, 5*time.Second)
	require.NoError(t, err)
	assert.True(t, approved)
	assert.False(t, timedOut)
	assert.Equal(t, "alice", by)
}

// TestAwaitDecision_LoginHumanStep_CapturesTypedCode proves the carrier leg: the
// person's code arrives on its own live message, the Orchestrator joins it to
// the approval that says a code was supplied, and the host captures it for
// humanStepRequester.RequestCode. The code is NOT part of AwaitDecision's return
// (approved/by/timedOut only), so it never flows through a path a log or the
// model reads; it rides out-of-band on the host and is take-cleared.
func TestAwaitDecision_LoginHumanStep_CapturesTypedCode(t *testing.T) {
	orch := approval.New()
	l := loginHumanStepLoop(orch, nil)
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("enter the emailed code"))
	require.NoError(t, err)

	go func() {
		time.Sleep(10 * time.Millisecond)
		orch.DeliverResponse(reqID, "123456")
		orch.DeliverDecision(reqID, approval.Decision{Approved: true, ApproverID: "alice", ResponseSupplied: true})
	}()

	approved, by, timedOut, err := h.AwaitDecision(context.Background(), reqID, 5*time.Second)
	require.NoError(t, err)
	assert.True(t, approved)
	assert.False(t, timedOut)
	assert.Equal(t, "alice", by)

	// The code was captured on the host, take-and-clear.
	code, lost := h.takeHumanStepCode()
	assert.Equal(t, "123456", code, "the typed code must be captured on the host for RequestCode to read")
	assert.False(t, lost)
	code, lost = h.takeHumanStepCode()
	assert.Empty(t, code, "the code must be cleared after the first read (never lingers)")
	assert.False(t, lost)
}

// TestAwaitDecision_LoginHumanStep_ReplayedApprovalReportsTheCodeLost is the
// restart case. A runner that restarted after the person answered resumes on a
// replay of the retained resolution: it says a code was supplied, and the live
// message that carried the code is long gone. The step must come back as an
// approval whose code is LOST, so the tool fails it cleanly, and never as an
// approval with no code required.
func TestAwaitDecision_LoginHumanStep_ReplayedApprovalReportsTheCodeLost(t *testing.T) {
	orch := approval.New()
	orch.SetResponseGrace(20 * time.Millisecond)
	l := loginHumanStepLoop(orch, nil)
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("enter the emailed code"))
	require.NoError(t, err)

	go func() {
		time.Sleep(10 * time.Millisecond)
		// The replayed applied envelope, with no response message behind it.
		orch.DeliverDecision(reqID, approval.Decision{Approved: true, ApproverID: "alice", ResponseSupplied: true})
	}()

	approved, _, timedOut, err := h.AwaitDecision(context.Background(), reqID, 5*time.Second)
	require.NoError(t, err)
	assert.True(t, approved, "the person did approve")
	assert.False(t, timedOut)

	code, lost := h.takeHumanStepCode()
	assert.Empty(t, code, "there is no code to type")
	assert.True(t, lost, "and the host must say it was lost, not that none was given")
}

// TestAwaitDecision_LoginHumanStep_DenyCapturesNoCode proves a deny captures no
// code — a declined card types nothing even if a response message rode along.
func TestAwaitDecision_LoginHumanStep_DenyCapturesNoCode(t *testing.T) {
	orch := approval.New()
	l := loginHumanStepLoop(orch, nil)
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("enter the code"))
	require.NoError(t, err)

	go func() {
		time.Sleep(10 * time.Millisecond)
		orch.DeliverResponse(reqID, "should-not-type")
		orch.DeliverDecision(reqID, approval.Decision{Approved: false, ApproverID: "bob"})
	}()

	approved, _, _, err := h.AwaitDecision(context.Background(), reqID, 5*time.Second)
	require.NoError(t, err)
	assert.False(t, approved)
	code, lost := h.takeHumanStepCode()
	assert.Empty(t, code, "a denied card must capture no code")
	assert.False(t, lost)
}

// TestAwaitDecision_LoginHumanStep_Deny proves an explicit decline resumes as
// approved=false (not a timeout).
func TestAwaitDecision_LoginHumanStep_Deny(t *testing.T) {
	orch := approval.New()
	l := loginHumanStepLoop(orch, nil)
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("approve the push"))
	require.NoError(t, err)

	go func() {
		time.Sleep(10 * time.Millisecond)
		orch.DeliverDecision(reqID, approval.Decision{Approved: false, ApproverID: "bob"})
	}()

	approved, by, timedOut, err := h.AwaitDecision(context.Background(), reqID, 5*time.Second)
	require.NoError(t, err)
	assert.False(t, approved)
	assert.False(t, timedOut)
	assert.Equal(t, "bob", by)
}

// TestAwaitDecision_LoginHumanStep_TimeoutFailsClosed is Review Focus 5: a lapsed
// confirm resolves timedOut=true / approved=false (the call does NOT silently
// succeed) AND clears channelsd's surface with an interaction_applied(expired),
// so the browser card never strands with live buttons.
func TestAwaitDecision_LoginHumanStep_TimeoutFailsClosed(t *testing.T) {
	orch := approval.New()
	var applied []channelevents.Envelope
	l := loginHumanStepLoop(orch, nil)
	l.TimeoutAppliedPublish = func(_ context.Context, _, _ string, env channelevents.Envelope) error {
		applied = append(applied, env)
		return nil
	}
	h := newRunnerHost(l, hostSession{Namespace: "ns", Name: "s"})

	reqID, err := h.PublishApproval(context.Background(), loginHumanStepAsk("approve the push"))
	require.NoError(t, err)

	// No decision delivered: the deadline elapses. A timeout is a sticky deny,
	// never a Halt.
	approved, _, timedOut, err := h.AwaitDecision(context.Background(), reqID, 20*time.Millisecond)
	require.NoError(t, err)
	assert.True(t, timedOut, "a lapsed confirm must report timedOut")
	assert.False(t, approved, "a lapsed confirm must NOT silently succeed (fail-closed)")

	require.Len(t, applied, 1, "timeout must publish exactly one applied envelope to clear channelsd's surface")
	assert.Equal(t, channelevents.KindInteractionApplied, applied[0].Kind)
	var pl channelevents.InteractionAppliedPayload
	require.NoError(t, json.Unmarshal(applied[0].Payload, &pl))
	assert.Equal(t, categories.LoginHumanStep, pl.Category)
	assert.Equal(t, reqID, pl.RequestRef)
	assert.Equal(t, channelevents.OutcomeExpired, pl.Outcome)
}
