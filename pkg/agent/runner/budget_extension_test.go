package runner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	lifecyclekind "github.com/authzed/openagentprimitives/pkg/memory/kinds/lifecycle"
)

// budgetExtensionFixture is a channel-attached loop over a fake cluster that
// has used 2h1m of a 2h time budget, with everything it emits captured.
type budgetExtensionFixture struct {
	loop      *Loop
	mem       memory.Memory
	published []channelevents.Envelope
	causes    []string
}

func newBudgetExtensionFixture(t *testing.T, status spiceboxv1alpha1.AgentSessionStatus) *budgetExtensionFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme), "AddToScheme")
	sess := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s", UID: "uid-1"},
		Status:     status,
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sess).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).Build()

	frozen := time.Date(2026, 3, 4, 15, 30, 0, 0, time.UTC)
	prevNow := hostNow
	hostNow = func() time.Time { return frozen }
	t.Cleanup(func() { hostNow = prevNow })

	f := &budgetExtensionFixture{mem: memory.NewLocal(inmem.NewBackend())}
	clock := NewRunClock(2*time.Hour+time.Minute+10*time.Second, func() time.Time { return frozen })
	f.loop = &Loop{
		SessionKey:      memory.NamespacedName{Namespace: "ns", Name: "s"},
		LifecycleMemory: f.mem,
		Status:          NewStatusPatcher(c, client.ObjectKeyFromObject(sess)),
		ChannelAttached: true,
		ChannelKind:     "fake",
		RunClock:        clock,
		Budget: NewBudget(spiceboxv1alpha1.BudgetConfig{
			MaxDuration: metav1.Duration{Duration: 2 * time.Hour},
		}, clock, frozen),
		BudgetExtensionOffer: 2 * time.Hour,
		SpiceDBLookupSubjects: func(_ context.Context, resource, permission string) ([]string, error) {
			assert.Equal(t, "agentsession:ns/s", resource)
			assert.Equal(t, "approve", permission)
			return []string{"user:owner@corp.example"}, nil
		},
		InteractionRequestPublish: func(_ context.Context, ns, name string, env channelevents.Envelope) error {
			assert.Equal(t, "ns/s", ns+"/"+name)
			f.published = append(f.published, env)
			return nil
		},
		PublishTurnActivity: func(_ context.Context, active bool, cause string, _ uint64, _ string) {
			assert.False(t, active)
			f.causes = append(f.causes, cause)
		},
	}
	return f
}

func (f *budgetExtensionFixture) session(t *testing.T) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, f.loop.Status.Get(context.Background(), &got), "Get the session")
	return &got
}

func (f *budgetExtensionFixture) events(t *testing.T) []lifecyclecore.Event {
	t.Helper()
	events, err := lifecyclekind.Events(memory.WithSystemApproval(context.Background(), "test"), f.mem,
		memory.Scope{Kind: "session", ID: "ns/s"})
	require.NoError(t, err, "read the lifecycle log")
	return events
}

func captureDefaultLog(t *testing.T) *failClosedLog {
	t.Helper()
	logs, prev := &failClosedLog{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

func TestFailBudget_BudgetExtension_ParksAndAsks(t *testing.T) {
	cases := []struct {
		name      string
		priorAsks int32
		wantAsk   int32
		wantRef   string
	}{
		{name: "first time over: parks and publishes ask 1", wantAsk: 1, wantRef: "budget-extension-ns-s-uid-1-1"},
		{name: "over again after a grant: publishes ask 2 under its own ref", priorAsks: 1, wantAsk: 2, wantRef: "budget-extension-ns-s-uid-1-2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newBudgetExtensionFixture(t, spiceboxv1alpha1.AgentSessionStatus{
				Phase:               spiceboxv1alpha1.AgentSessionPhaseRunning,
				BudgetExtensionAsks: tc.priorAsks,
			})
			require.NoError(t, f.loop.failBudget(memory.WithSystemApproval(context.Background(), "test"), BudgetReasonDuration))

			require.Len(t, f.published, 1, "exactly one request")
			require.Equal(t, channelevents.KindInteractionRequest, f.published[0].Kind)
			var pl channelevents.InteractionRequestPayload
			require.NoError(t, json.Unmarshal(f.published[0].Payload, &pl))
			deadline := time.Date(2026, 3, 5, 15, 30, 0, 0, time.UTC)
			assert.Equal(t, channelevents.InteractionRequestPayload{
				AgentSessionRef: channelevents.SessionRef{Namespace: "ns", Name: "s"},
				Category:        categories.BudgetExtension,
				RequestRef:      tc.wantRef,
				Lead:            "⏳ This agent has used its time budget",
				Body:            "Used 2h1m of 2h. It is paused and will stop on Mar 5, 15:30 UTC unless an owner extends it.",
				Actions: []channelevents.InteractionAction{
					{ID: "extend", Label: "Extend by 2h", Style: channelevents.ActionStylePrimary, Kind: channelevents.ActionKindDecision},
					{ID: "stop", Label: "Stop", Style: channelevents.ActionStyleDanger, Kind: channelevents.ActionKindDecision},
				},
				Audience: channelevents.InteractionAudience{
					Scope:          channelevents.AudienceApprovers,
					Approvers:      []channelevents.ExternalIdentity{{Kind: "fake", Subject: "user:owner@corp.example"}},
					PublicNote:     true,
					PublicNoteBody: "This agent has used its time budget and is paused until an owner decides whether to extend it.",
				},
				ExpiresAt: &deadline,
			}, pl)

			got := f.session(t)
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
			assert.Equal(t, tc.wantAsk, got.Status.BudgetExtensionAsks)
			assert.Equal(t, pl.RequestRef, spiceboxv1alpha1.BudgetExtensionRequestRef(got),
				"the ref read back from status must name the published request")
			assert.Empty(t, got.Status.FailureReason)

			// The whole log: any later exit event would move the phase off the park.
			events := f.events(t)
			require.Len(t, events, 1, "the ask is the only lifecycle event, got %#v", events)
			asked, ok := events[0].(lifecyclecore.BudgetExtensionAsked)
			require.True(t, ok, "got %T", events[0])
			assert.Equal(t, tc.wantAsk, asked.Ask)
			assert.Equal(t, []string{channelevents.PauseCauseBudget}, f.causes)
		})
	}
}

func TestFailBudget_BudgetExtension_FailsAsBefore(t *testing.T) {
	cases := []struct {
		name        string
		checkReason string
		mutate      func(*Loop)
		wantReason  string
		wantLog     string
	}{
		{
			name: "no offer: Failed/BudgetExceeded", checkReason: BudgetReasonDuration,
			mutate:     func(l *Loop) { l.BudgetExtensionOffer = 0 },
			wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget,
		},
		{
			name: "not channel-attached: Failed/BudgetExceeded", checkReason: BudgetReasonDuration,
			mutate:     func(l *Loop) { l.ChannelAttached = false },
			wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget,
		},
		{
			name: "no approvers: Failed/BudgetExceeded, logged", checkReason: BudgetReasonDuration,
			mutate: func(l *Loop) {
				l.SpiceDBLookupSubjects = func(context.Context, string, string) ([]string, error) { return nil, nil }
			},
			wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget,
			wantLog:    "no resolvable approvers",
		},
		{
			name: "approver lookup errors: Failed/BudgetExceeded, logged", checkReason: BudgetReasonDuration,
			mutate: func(l *Loop) {
				l.SpiceDBLookupSubjects = func(context.Context, string, string) ([]string, error) {
					return nil, errors.New("lookup unavailable")
				}
			},
			wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget,
			wantLog:    "lookup unavailable",
		},
		{
			name: "publish errors: Failed/BudgetExceeded, logged", checkReason: BudgetReasonDuration,
			mutate: func(l *Loop) {
				l.InteractionRequestPublish = func(context.Context, string, string, channelevents.Envelope) error {
					return errors.New("bus closed")
				}
			},
			wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget,
			wantLog:    "bus closed",
		},
		{
			name: "publisher not wired: Failed/BudgetExceeded, logged", checkReason: BudgetReasonDuration,
			mutate:     func(l *Loop) { l.InteractionRequestPublish = nil },
			wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget,
			wantLog:    "publish hook not configured",
		},
		{name: "maxTurns with an offer: Failed/BudgetExceeded", checkReason: BudgetReasonTurns, wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget},
		{name: "maxTokens with an offer: Failed/BudgetExceeded", checkReason: BudgetReasonTokens, wantReason: spiceboxv1alpha1.ReasonAgentSessionBudget},
		{name: "sessionExpiration with an offer: Failed/SessionExpired", checkReason: BudgetReasonExpired, wantReason: spiceboxv1alpha1.ReasonAgentSessionExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureDefaultLog(t)
			f := newBudgetExtensionFixture(t, spiceboxv1alpha1.AgentSessionStatus{Phase: spiceboxv1alpha1.AgentSessionPhaseRunning})
			if tc.mutate != nil {
				tc.mutate(f.loop)
			}
			require.NoError(t, f.loop.failBudget(memory.WithSystemApproval(context.Background(), "test"), tc.checkReason))

			got := f.session(t)
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
			assert.Equal(t, tc.wantReason, got.Status.FailureReason)
			assert.Zero(t, got.Status.BudgetExtensionAsks)
			assert.Empty(t, f.published)
			assert.Equal(t, []string{channelevents.PauseCauseFailed}, f.causes)
			for _, ev := range f.events(t) {
				_, asked := ev.(lifecyclecore.BudgetExtensionAsked)
				assert.False(t, asked, "must not record an ask")
			}
			if tc.wantLog != "" {
				assert.Contains(t, logs.String(), tc.wantLog)
			}
		})
	}
}

func TestFailBudget_BudgetExtension_LocalModeFails(t *testing.T) {
	f := newBudgetExtensionFixture(t, spiceboxv1alpha1.AgentSessionStatus{})
	f.loop.Status = LocalStatusPatcher()
	require.NoError(t, f.loop.failBudget(memory.WithSystemApproval(context.Background(), "test"), BudgetReasonDuration))
	assert.Equal(t, &LocalFailure{Reason: spiceboxv1alpha1.ReasonAgentSessionBudget, Message: BudgetReasonDuration},
		f.loop.Status.LocalFailure())
	assert.Empty(t, f.published)
}

func TestWriteAwaitingBudgetExtension(t *testing.T) {
	ctx := context.Background()

	t.Run("live session: parks, swaps the conditions, and a repeated write does not bump twice", func(t *testing.T) {
		f := newBudgetExtensionFixture(t, spiceboxv1alpha1.AgentSessionStatus{
			Phase: spiceboxv1alpha1.AgentSessionPhaseRunning,
			Conditions: []metav1.Condition{{
				Type: spiceboxv1alpha1.AgentSessionConditionIdle, Status: metav1.ConditionTrue,
				Reason: "Idle", LastTransitionTime: metav1.Now(),
			}},
		})
		require.NoError(t, f.loop.Status.WriteAwaitingBudgetExtension(ctx, 1, "waiting"))
		require.NoError(t, f.loop.Status.WriteAwaitingBudgetExtension(ctx, 1, "waiting"))

		got := f.session(t)
		assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
		assert.EqualValues(t, 1, got.Status.BudgetExtensionAsks)
		assert.Nil(t, apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionIdle))
		cond := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAwaitingBudgetExtension)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBudget, cond.Reason)
		assert.Equal(t, "waiting", cond.Message)
	})

	t.Run("terminal session: left alone", func(t *testing.T) {
		f := newBudgetExtensionFixture(t, spiceboxv1alpha1.AgentSessionStatus{Phase: spiceboxv1alpha1.AgentSessionPhaseFailed})
		require.NoError(t, f.loop.Status.WriteAwaitingBudgetExtension(ctx, 1, "waiting"))
		got := f.session(t)
		assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
		assert.Zero(t, got.Status.BudgetExtensionAsks)
	})

	t.Run("local mode: captured as a LocalFailure", func(t *testing.T) {
		s := LocalStatusPatcher()
		require.NoError(t, s.WriteAwaitingBudgetExtension(ctx, 1, "waiting"))
		assert.Equal(t, &LocalFailure{Reason: spiceboxv1alpha1.ReasonAgentSessionBudget, Message: "waiting"}, s.LocalFailure())
	})
}
