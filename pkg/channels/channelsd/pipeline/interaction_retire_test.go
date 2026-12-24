package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/testsupport"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

// retireFixture is a session whose budget_extension prompt was parked by the
// production request handler and retained by the relay, then moved to the
// state under test.
type retireFixture struct {
	p   *Pipeline
	cli client.Client
	bus *fakeNATS
	mem memory.Memory
	key client.ObjectKey
	ref string
}

func newRetireFixture(t *testing.T, category string, then func(s *spiceboxv1alpha1.AgentSession, ref string)) retireFixture {
	t.Helper()
	testsupport.WithRegistrySnapshot(t)
	channelinteractions.ResetBindings()

	ctx := context.Background()
	f := retireFixture{cli: newFakeK8sClientWithExistingSession(t, "U_ALICE"), bus: &fakeNATS{}, mem: newTestMemory(t), key: sessKeyForFixture()}
	f.p = newTestPipeline(t, f.cli, &fakeAuthz{checkApproveResult: true}, f.bus)
	f.p.Mem = f.mem
	BindBudgetExtensionHandler(f.p)

	sess := f.session(t)
	sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension
	sess.Status.BudgetExtensionAsks = 1
	sess.Status.BudgetExtensionOffer = &metav1.Duration{Duration: 2 * time.Hour}
	require.NoError(t, f.cli.Status().Update(ctx, sess), "park the session")
	f.ref = spiceboxv1alpha1.BudgetExtensionRequestRef(sess)

	req := approversFixtureRequest(channelevents.ExternalIdentity{Kind: "slack", ExternalID: "U_ALICE", Email: "alice@example.com"})
	req.Lead = "Time budget used"
	req.Category, req.RequestRef = category, f.ref
	req.AgentSessionRef = channelevents.SessionRef{Namespace: f.key.Namespace, Name: f.key.Name}
	req.Actions = []channelevents.InteractionAction{{ID: "extend", Label: "Extend", Kind: channelevents.ActionKindDecision}}
	env, err := channelevents.BuildEnvelope(f.key.Namespace, f.key.Name, channelevents.KindInteractionRequest, req)
	require.NoError(t, err)
	require.NoError(t, f.p.HandleInteractionRequest(ctx, env), "park the prompt")
	notePendingInteractionRequest(t, f.mem, f.key, category, f.ref, req)

	sess = f.session(t)
	require.Len(t, sess.Status.PendingInteractions, 1, "prompt parked")
	then(sess, f.ref)
	require.NoError(t, f.cli.Status().Update(ctx, sess), "move the session on")
	return f
}

func (f retireFixture) session(t *testing.T) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	var s spiceboxv1alpha1.AgentSession
	require.NoError(t, f.cli.Get(context.Background(), f.key, &s))
	return &s
}

// cards returns the outcomes published to the surface.
func (f retireFixture) cards(t *testing.T) []channelevents.InteractionAppliedPayload {
	t.Helper()
	var out []channelevents.InteractionAppliedPayload
	for i, subject := range f.bus.subjects {
		if !strings.HasSuffix(subject, ".out."+string(channelevents.KindInteractionApplied)) {
			continue
		}
		var env channelevents.Envelope
		require.NoError(t, json.Unmarshal(f.bus.payloads[i], &env))
		var pl channelevents.InteractionAppliedPayload
		require.NoError(t, json.Unmarshal(env.Payload, &pl))
		out = append(out, pl)
	}
	return out
}

func (f retireFixture) assertRetired(t *testing.T) {
	t.Helper()
	got := f.session(t)
	assert.Empty(t, got.Status.PendingInteractions, "pending entry")
	assert.True(t, meta.IsStatusConditionFalse(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionBudgetExtensionPending), "pending condition")
}

func failedOverBudget(s *spiceboxv1alpha1.AgentSession, _ string) {
	s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseFailed
	s.Status.FailureReason = spiceboxv1alpha1.ReasonAgentSessionBudget
}

// extensionTimedOut is failedOverBudget as the operator leaves it when the
// deadline passed with no answer.
func extensionTimedOut(s *spiceboxv1alpha1.AgentSession, ref string) {
	failedOverBudget(s, ref)
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension, Status: metav1.ConditionFalse,
		Reason: spiceboxv1alpha1.ReasonBudgetExtensionTimedOut,
	})
}

// extensionUndelivered is the same for a request that never reached the owners.
func extensionUndelivered(s *spiceboxv1alpha1.AgentSession, ref string) {
	failedOverBudget(s, ref)
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension, Status: metav1.ConditionFalse,
		Reason: spiceboxv1alpha1.ReasonAgentSessionBudget,
	})
}

func inPhase(phase string) func(*spiceboxv1alpha1.AgentSession, string) {
	return func(s *spiceboxv1alpha1.AgentSession, _ string) { s.Status.Phase = phase }
}

// Each case observes the session twice: a prompt is retired at most once, and
// one that must be left alone stays that way.
func TestRetireUnansweredInteractions(t *testing.T) {
	cases := []struct {
		name     string
		category string
		then     func(*spiceboxv1alpha1.AgentSession, string)
		noMemory bool
		wantText string // empty: the prompt is left untouched
	}{
		{name: "failed at the deadline: resolved as unanswered", then: extensionTimedOut, wantText: "No owner answered in time."},
		{name: "failed because the request was not delivered: resolved without blaming the owners", then: extensionUndelivered, wantText: "This request is no longer open."},
		{name: "no memory facade: still resolved and cleared", then: extensionTimedOut, noMemory: true, wantText: "No owner answered in time."},
		{
			name: "failed for another reason: resolved without blaming the owners",
			then: func(s *spiceboxv1alpha1.AgentSession, _ string) {
				s.Status.Phase, s.Status.FailureReason = spiceboxv1alpha1.AgentSessionPhaseFailed, "SomethingElse"
			},
			wantText: "This request is no longer open.",
		},
		{name: "succeeded: resolved as no longer open", then: inPhase(spiceboxv1alpha1.AgentSessionPhaseSucceeded), wantText: "This request is no longer open."},
		{name: "still parked: untouched", then: inPhase(spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension)},
		{name: "on hold: untouched", then: inPhase(spiceboxv1alpha1.AgentSessionPhaseHeld)},
		{name: "running: untouched", then: inPhase(spiceboxv1alpha1.AgentSessionPhaseRunning)},
		{
			name: "failed after a recorded decision: untouched",
			then: func(s *spiceboxv1alpha1.AgentSession, ref string) {
				failedOverBudget(s, ref)
				s.Status.BudgetExtensions = []spiceboxv1alpha1.BudgetExtensionDecision{{
					RequestRef: ref, Outcome: spiceboxv1alpha1.BudgetExtensionDeclined,
					DecidedBy: "user:alice", DecidedAt: metav1.Now(),
				}}
			},
		},
		{name: "a category that did not opt in: untouched", category: categories.ToolApproval, then: failedOverBudget},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			category := tc.category
			if category == "" {
				category = categories.BudgetExtension
			}
			f := newRetireFixture(t, category, tc.then)
			if tc.noMemory {
				f.p.Mem = nil
			}
			for range 2 {
				require.NoError(t, f.p.RetireUnansweredInteractions(context.Background(), f.session(t)))
			}
			cards := f.cards(t)
			if tc.wantText == "" {
				assert.Empty(t, cards, "no card edit")
				assert.Len(t, f.session(t).Status.PendingInteractions, 1, "entry kept")
				return
			}
			if assert.Len(t, cards, 1, "exactly one card edit") {
				assert.Equal(t, channelevents.OutcomeExpired, cards[0].Outcome)
				assert.Equal(t, tc.wantText, cards[0].OutcomeText)
				assert.Equal(t, f.ref, cards[0].RequestRef)
				assert.Nil(t, cards[0].DecidedBy)
				assert.Empty(t, cards[0].Reason, "surfaces append the reason to the text")
			}
			f.assertRetired(t)
		})
	}
}

// A restarted channelsd, or one reading a session its own clear has not reached
// yet, observes the entry again. The retained outcome keeps it from editing the
// card twice.
func TestRetireUnansweredInteractions_StaleObservationDoesNotEditAgain(t *testing.T) {
	f := newRetireFixture(t, categories.BudgetExtension, extensionTimedOut)
	stale := f.session(t)
	require.NoError(t, f.p.RetireUnansweredInteractions(context.Background(), stale.DeepCopy()))

	restarted := newTestPipeline(t, f.cli, &fakeAuthz{}, f.bus)
	restarted.Mem = f.mem
	before := f.session(t).ResourceVersion
	require.NoError(t, restarted.RetireUnansweredInteractions(context.Background(), stale))

	assert.Len(t, f.cards(t), 1, "one card edit")
	assert.Equal(t, before, f.session(t).ResourceVersion, "no second status write")
}

// Either half can fail. The error names the session and the request, and the
// entry stays, so a later observation finishes the job.
func TestRetireUnansweredInteractions_FailureIsRetried(t *testing.T) {
	cases := []struct {
		name string
		fail func(t *testing.T, f retireFixture) (restore func())
		// wantCards counts attempted card edits; the bus records a refused one.
		wantCards int
	}{
		{
			name: "card edit cannot be published: retried on the next observation",
			fail: func(_ *testing.T, f retireFixture) func() {
				f.bus.failSubjectSuffix = ".out." + string(channelevents.KindInteractionApplied)
				return func() { f.bus.failSubjectSuffix = "" }
			},
			wantCards: 2,
		},
		{
			name: "status write keeps conflicting: retried on the next observation",
			fail: func(t *testing.T, f retireFixture) func() {
				withFastApprovalStatusBackoff(t)
				f.p.K8s, _ = conflictStatusPatches(t, f.cli, -1, nil)
				return func() { f.p.K8s = f.cli }
			},
			wantCards: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { t.Log(args) }, funcr.Options{}))
			f := newRetireFixture(t, categories.BudgetExtension, extensionTimedOut)
			restore := tc.fail(t, f)

			err := f.p.RetireUnansweredInteractions(ctx, f.session(t))
			require.Error(t, err)
			assert.ErrorContains(t, err, f.key.String())
			assert.ErrorContains(t, err, f.ref)
			require.Len(t, f.session(t).Status.PendingInteractions, 1, "entry kept for the retry")

			restore()
			require.NoError(t, f.p.RetireUnansweredInteractions(ctx, f.session(t)))
			cards := f.cards(t)
			require.Len(t, cards, tc.wantCards, "card edits")
			assert.Equal(t, "No owner answered in time.", cards[len(cards)-1].OutcomeText)
			f.assertRetired(t)
		})
	}
}
