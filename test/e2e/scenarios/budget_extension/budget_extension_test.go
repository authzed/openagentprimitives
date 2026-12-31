//go:build e2e

// Package budget_extension_test is the end-to-end scenario for a session that
// reaches budget.maxDuration: the runner parks it and asks its owners for more
// time, an owner answers in the channel, and the operator resumes or fails it.
//
// Nothing waits out an hour. The runner seeds its run clock from
// status.runDuration when it starts, so patching that field while no runner is
// executing makes the next one find its cap already used, at the budget check
// before its first LLM call.
package budget_extension_test

import (
	"context"
	_ "embed"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	fakekind "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/fake"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/test/e2e"
)

//go:embed manifests.yaml
var manifests string

const (
	budgetClass      = "budget-agent"
	ownerEmail       = "owner@example.com"
	participantEmail = "participant@example.com"

	stepTimeout = 60 * time.Second
)

func TestBudgetExtension(t *testing.T) {
	t.Run("extended twice: each grant adds an hour and the waiting message is answered", func(t *testing.T) {
		var released sync.Once
		gate := make(chan struct{})
		release := func() { released.Do(func() { close(gate) }) }
		// The resumed runner waits on the LLM call after its answer, so Running
		// is a state the test can observe and not a moment it has to catch. Not
		// on the call before: with no runner Pod to become ready, this harness
		// shows Running only once a first LLM reply has been counted.
		s := startSession(t, func(llm *e2e.ScriptedLLM) {
			llm.OnUserMessage("second question").Reply(e2e.RespondToUser("second answer"))
			llm.OnUserMessage("second question").ReplyFn(func() []e2e.ReplyPart {
				<-gate
				return []e2e.ReplyPart{e2e.EndTurn()}
			})
			llm.OnUserMessage("third question").Reply(e2e.RespondToUser("third answer"))
		})
		// After the harness's own cleanup is registered, so that on a failure
		// this runs first and the harness is not left waiting for the runner.
		t.Cleanup(release)

		first := s.parkAt(time.Hour, "second question")
		s.click(first, "extend", ownerEmail)
		applied := s.waitApplied(first)
		assert.Equal(t, channelevents.OutcomeApproved, applied.Outcome)
		assert.Equal(t, "Extended by 1h", applied.OutcomeText)

		s.eventually(func(sess *spiceboxv1alpha1.AgentSession) bool {
			return sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhaseRunning
		}, "the session runs again after the first grant")
		s.eventually(func(sess *spiceboxv1alpha1.AgentSession) bool {
			return len(pendingExtensions(sess)) == 0
		}, "the answered request is no longer pending")
		resumed := s.get()
		require.NotNil(t, resumed.Status.EffectiveSettings)
		assert.Equal(t, 2*time.Hour, resumed.Status.EffectiveSettings.Budget.MaxDuration.Duration)
		// Before the reply is awaited: a harness Expect* that times out dumps the
		// scripted LLM's requests, which blocks for as long as a reply is held.
		release()
		s.h.ExpectAgentReply(e2e.Contains("second answer"))
		s.waitSettledIdle()

		second := s.parkAt(2*time.Hour, "third question")
		assert.NotEqual(t, first.Payload.RequestRef, second.Payload.RequestRef, "each ask has its own ref")
		s.click(second, "extend", ownerEmail)
		s.h.ExpectAgentReply(e2e.Contains("third answer"))
		s.waitSettledIdle()

		done := s.get()
		require.Len(t, done.Status.BudgetExtensions, 2)
		for i, ref := range []string{first.Payload.RequestRef, second.Payload.RequestRef} {
			assert.Equal(t, ref, done.Status.BudgetExtensions[i].RequestRef)
			assert.Equal(t, spiceboxv1alpha1.BudgetExtensionGranted, done.Status.BudgetExtensions[i].Outcome)
			assert.Equal(t, time.Hour, done.Status.BudgetExtensions[i].Amount.Duration)
		}
		require.NotNil(t, done.Status.EffectiveSettings)
		assert.Equal(t, 3*time.Hour, done.Status.EffectiveSettings.Budget.MaxDuration.Duration)
		s.h.AssertAllRulesConsumed()
	})

	t.Run("a participant who is not an owner clicks extend: refused, still parked", func(t *testing.T) {
		s := startSession(t, func(llm *e2e.ScriptedLLM) {
			llm.OnUserMessage("let me in").Reply(e2e.RespondToUser("welcome"))
		})
		s.joinParticipant()
		prompt := s.parkAt(time.Hour, "second question")

		s.click(prompt, "extend", participantEmail)

		var rejection channelevents.InteractionDecisionRejectedPayload
		e2e.Eventually(t, stepTimeout, func() bool {
			for _, r := range s.driver().InteractionRejections() {
				if r.Payload.RequestRef == prompt.Payload.RequestRef {
					rejection = r.Payload
					return true
				}
			}
			return false
		}, "the participant is told the click was refused")
		assert.Equal(t, "not_authorized", rejection.Class)

		sess := s.get()
		assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, sess.Status.Phase)
		assert.Empty(t, sess.Status.BudgetExtensions)
		assert.Len(t, pendingExtensions(sess), 1, "the request stays open for an owner")
	})

	t.Run("an owner clicks stop: Failed as over budget", func(t *testing.T) {
		s := startSession(t, nil)
		prompt := s.parkAt(time.Hour, "second question")

		s.click(prompt, "stop", ownerEmail)
		assert.Equal(t, channelevents.OutcomeDenied, s.waitApplied(prompt).Outcome)

		s.eventually(func(sess *spiceboxv1alpha1.AgentSession) bool {
			return sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhaseFailed
		}, "the stopped session fails")
		sess := s.get()
		assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBudget, sess.Status.FailureReason)
		failed := meta.FindStatusCondition(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
		require.NotNil(t, failed)
		assert.Equal(t, "MaxDurationExceeded: an owner declined to extend the time budget", failed.Message)
		require.Len(t, sess.Status.BudgetExtensions, 1)
		assert.Equal(t, spiceboxv1alpha1.BudgetExtensionDeclined, sess.Status.BudgetExtensions[0].Outcome)
	})
}

// scenario is one harness holding one session that has answered its owner's
// first message.
type scenario struct {
	t   *testing.T
	h   *e2e.Harness
	key client.ObjectKey
}

// startSession boots a harness and takes a session through its first turn to
// Idle. script adds the replies the rest of the test needs. They are registered
// before the rule that ends a turn once its reply is delivered: rules match in
// registration order, and that one matches every later request too.
func startSession(t *testing.T, script func(*e2e.ScriptedLLM)) *scenario {
	t.Helper()
	h := e2e.Start(t, e2e.Options{
		ExtraManifests: []string{manifests},
		DefaultUser:    ownerEmail,
		DefaultTimeout: stepTimeout,
	})
	h.WaitForAgentClassValid(budgetClass, stepTimeout)

	h.LLM.OnUserMessage("first question").Reply(e2e.RespondToUser("first answer"))
	if script != nil {
		script(h.LLM)
	}
	h.LLM.OnToolResult("respond_to_user", e2e.AnyResult()).Reply(e2e.EndTurn()).Repeating()

	h.SendUserMessage("first question")
	h.ExpectAgentReply(e2e.Contains("first answer"))

	ns, name := h.SessionRef()
	s := &scenario{t: t, h: h, key: client.ObjectKey{Namespace: ns, Name: name}}
	s.waitSettledIdle()
	return s
}

// joinParticipant has a second person join the conversation with the owner's
// approval, which lets them talk to the agent and nothing more.
func (s *scenario) joinParticipant() {
	s.t.Helper()
	s.h.SendUserMessage("let me in", e2e.AsUser(participantEmail))
	s.h.ExpectSessionJoinPrompt(e2e.JoinFromRequester(participantEmail)).Approve(e2e.AsUser(ownerEmail))
	s.h.ExpectAgentReply(e2e.Contains("welcome"))
	s.waitSettledIdle()

	participant, err := identity.FromExternal("fake", "", participantEmail, participantEmail).Subject()
	require.NoError(s.t, err)
	ref := "agentsession:" + s.key.String()
	s.h.AssertSpiceDB(ref, "interact", participant, true)
	s.h.AssertSpiceDB(ref, "approve", participant, false)
}

// parkAt makes the idle session's recorded run-time used, its whole cap, then
// sends message and returns the extension request the session parks on. It
// returns only once the request can be answered: the prompt goes out before the
// park is written, and a click in between is told to try again.
func (s *scenario) parkAt(used time.Duration, message string) fakekind.InteractionPrompt {
	s.t.Helper()
	before := s.get()
	require.NotNil(s.t, before.Status.EffectiveSettings)
	require.Equal(s.t, used, before.Status.EffectiveSettings.Budget.MaxDuration.Duration,
		"the run-time to record must be exactly the session's cap")
	require.NotNil(s.t, before.Status.BudgetExtensionOffer, "the operator publishes an offer")
	require.Equal(s.t, time.Hour, before.Status.BudgetExtensionOffer.Duration)
	llmCalls := len(s.h.LLM.Requests())

	base := before.DeepCopy()
	before.Status.RunDuration = &metav1.Duration{Duration: used}
	require.NoError(s.t, s.h.K8s.Status().Patch(context.Background(), before, client.MergeFrom(base)))

	s.h.SendUserMessage(message)
	s.eventually(func(sess *spiceboxv1alpha1.AgentSession) bool {
		return sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension &&
			spiceboxv1alpha1.BudgetExtensionOpen(sess) &&
			len(pendingExtensions(sess)) > 0
	}, "the session parks with its extension request pending")
	e2e.Eventually(s.t, stepTimeout, func() bool {
		return s.h.RunnerFactory().RunnerExited(s.key.Namespace, s.key.Name)
	}, "no runner keeps running while the session is parked")

	parked := s.get()
	ref := spiceboxv1alpha1.BudgetExtensionRequestRef(parked)
	pending := pendingExtensions(parked)
	require.Len(s.t, pending, 1)
	require.Equal(s.t, ref, pending[0].RequestID, "the pending entry is the current ask")
	assert.Len(s.t, s.h.LLM.Requests(), llmCalls, "a session over its cap makes no LLM call")

	var prompt fakekind.InteractionPrompt
	e2e.Eventually(s.t, stepTimeout, func() bool {
		for _, p := range s.driver().InteractionPrompts() {
			if p.Payload.Category == categories.BudgetExtension && p.Payload.RequestRef == ref {
				prompt = p
				return true
			}
		}
		return false
	}, "the extension request reaches the channel")
	return prompt
}

// click answers prompt the way a channel surface does.
func (s *scenario) click(prompt fakekind.InteractionPrompt, action, user string) {
	s.t.Helper()
	require.NoError(s.t, channelevents.PublishIn(s.h.NATS().Publish,
		s.key.Namespace, s.key.Name, channelevents.KindInteractionDecision,
		channelevents.InteractionDecisionPayload{
			AgentSessionRef: channelevents.SessionRef{Namespace: s.key.Namespace, Name: s.key.Name},
			Category:        prompt.Payload.Category,
			RequestRef:      prompt.Payload.RequestRef,
			ActionID:        action,
			Decider: channelevents.ExternalIdentity{
				Kind:       "fake",
				ExternalID: identity.RawExternalID(user),
				Email:      identity.Email(user),
			},
		}))
	require.NoError(s.t, s.h.NATS().Flush())
}

// waitApplied returns what prompt's card was resolved to.
func (s *scenario) waitApplied(prompt fakekind.InteractionPrompt) channelevents.InteractionAppliedPayload {
	s.t.Helper()
	var applied channelevents.InteractionAppliedPayload
	e2e.Eventually(s.t, stepTimeout, func() bool {
		for _, a := range s.driver().InteractionApplieds() {
			if a.Payload.RequestRef == prompt.Payload.RequestRef {
				applied = a.Payload
				return true
			}
		}
		return false
	}, "the answered request is resolved on the channel")
	return applied
}

// waitSettledIdle waits until the session is Idle, its runner has returned and
// no wake is outstanding. A runner writes its run-time once more on the way out,
// which would overwrite a patched status.runDuration, and the operator starts
// another one for as long as a wake is newer than the last it served.
func (s *scenario) waitSettledIdle() {
	s.t.Helper()
	s.eventually(func(sess *spiceboxv1alpha1.AgentSession) bool {
		return sess.Status.Phase == spiceboxv1alpha1.AgentSessionPhaseIdle &&
			!spiceboxv1alpha1.WakePending(sess) &&
			s.h.RunnerFactory().RunnerExited(s.key.Namespace, s.key.Name)
	}, "the session is Idle with no runner executing or due")
}

// eventually polls the session until ok. On a timeout it logs the last status
// read and not the harness's DumpState, which waits for the scripted LLM and so
// for a reply this test may be holding back.
func (s *scenario) eventually(ok func(*spiceboxv1alpha1.AgentSession) bool, msg string) {
	s.t.Helper()
	var last spiceboxv1alpha1.AgentSession
	defer func() {
		if !s.t.Failed() {
			return
		}
		status, err := json.MarshalIndent(last.Status, "", "  ")
		s.t.Logf("last status read (marshal err: %v):\n%s", err, status)
	}()
	e2e.Eventually(s.t, stepTimeout, func() bool {
		var sess spiceboxv1alpha1.AgentSession
		if err := s.h.K8s.Get(context.Background(), s.key, &sess); err != nil {
			s.t.Logf("read session: %v", err)
			return false
		}
		last = sess
		return ok(&last)
	}, msg)
}

func (s *scenario) get() *spiceboxv1alpha1.AgentSession {
	s.t.Helper()
	var sess spiceboxv1alpha1.AgentSession
	require.NoError(s.t, s.h.K8s.Get(context.Background(), s.key, &sess))
	return &sess
}

func (s *scenario) driver() *fakekind.Driver {
	s.t.Helper()
	ch := s.h.SingleChannel("budget extension scenario")
	drv := fakekind.DriverFor(ch.Namespace, ch.Name)
	require.NotNil(s.t, drv, "the fake channel's driver is registered")
	return drv
}

func pendingExtensions(sess *spiceboxv1alpha1.AgentSession) []spiceboxv1alpha1.PendingInteraction {
	var out []spiceboxv1alpha1.PendingInteraction
	for _, p := range sess.Status.PendingInteractions {
		if p.Category == categories.BudgetExtension {
			out = append(out, p)
		}
	}
	return out
}
