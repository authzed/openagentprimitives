package runner_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/authzed/openagentprimitives/pkg/agent/completion"
	"github.com/authzed/openagentprimitives/pkg/agent/completion/kinds/triggerconcluded"
	llmfake "github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state"
	"github.com/authzed/openagentprimitives/pkg/agent/session/state/triggerstatus"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github" // the trigger-status reporting input kind
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
)

const declineBypass = `,"bypass_reason":"Skipped: opened by an automation account"`

// declineFixture is a triggered (github-input) session whose class declares
// trigger-status-concluded, with an opening message to project onto. Every
// status.pinnedMessage the runner writes is recorded, in order, so a test can
// assert on what a reader saw DURING the run and not only where it ended.
type declineFixture struct {
	loop     *runner.Loop
	provider *llmfake.Provider
	client   client.Client

	mu     sync.Mutex
	badges []string
}

func newDeclineFixture(t *testing.T, script []llmfake.Step, onBypass func(ctx context.Context)) *declineFixture {
	t.Helper()
	f := &declineFixture{provider: llmfake.New(script)}

	sess := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: gateName, Namespace: gateNS, UID: gateUID, Generation: 1},
		Spec: spiceboxv1alpha1.AgentSessionSpec{
			InputChannel: &spiceboxv1alpha1.ChannelBinding{Name: "demo-gh", Kind: "github", Key: "pr:demo-org/demo-repo#1"},
		},
		Status: spiceboxv1alpha1.AgentSessionStatus{Phase: spiceboxv1alpha1.AgentSessionPhaseRunning},
	}
	f.client = fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(sess).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if err := cl.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				f.recordPinned(t, patch, obj)
				return nil
			},
		}).
		Build()

	key := memory.NamespacedName{Namespace: gateNS, Name: gateName}
	store := runner.LocalMemoryAdapter(memory.NewLocal(inmem.NewBackend()), key)
	sctx := &tool.SessionContext{
		Namespace: gateNS, Name: gateName, AgentSessionUID: gateUID,
		K8sClient: f.client,
		State:     fixedStateRegistry{triggerstatus.KindName: triggerstatus.NewStore(state.Deps{})},
	}
	reqs := []string{triggerconcluded.Key}
	f.loop = &runner.Loop{
		Provider: f.provider,
		Memory:   store,
		Status:   runner.NewStatusPatcher(f.client, client.ObjectKeyFromObject(sess)),
		Tools: []tool.Tool{meta.NewAgentWorkComplete(meta.CompletionConfig{
			Requirements: reqs,
			RecordBypass: func(ctx context.Context, _ completion.Bypass) error {
				if onBypass != nil {
					onBypass(ctx)
				}
				return nil
			},
		})},
		System:            "you are a test agent",
		UserPrompt:        "review the pull request",
		ChannelAttached:   true,
		HasSessionOpening: true,
		SessionContext:    sctx,
		AgentClass: &spiceboxv1alpha1.AgentClass{
			ObjectMeta: metav1.ObjectMeta{Name: "ac", Namespace: gateNS},
			Spec:       spiceboxv1alpha1.AgentClassSpec{CompletionRequirements: reqs},
		},
		AgentSession: sess,
		Budget: runner.NewBudget(spiceboxv1alpha1.BudgetConfig{
			MaxTurns: 50, MaxTokens: 100000, MaxDuration: metav1.Duration{Duration: time.Hour},
		}, nil, time.Now()),
		Model:      "test-model",
		MaxTokens:  1024,
		SessionKey: key,
	}
	return f
}

// recordPinned notes the badge of a status patch that touched pinnedMessage.
func (f *declineFixture) recordPinned(t *testing.T, patch client.Patch, obj client.Object) {
	data, err := patch.Data(obj)
	if err != nil {
		t.Errorf("read patch body: %v", err)
		return
	}
	var body struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	if json.Unmarshal(data, &body) != nil {
		return // not a JSON body; not a pinnedMessage write
	}
	raw, ok := body.Status["pinnedMessage"]
	if !ok {
		return
	}
	var p struct {
		Badge string `json:"badge"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Errorf("decode pinnedMessage patch %s: %v", raw, err)
		return
	}
	f.mu.Lock()
	f.badges = append(f.badges, p.Badge)
	f.mu.Unlock()
}

func (f *declineFixture) run(t *testing.T) {
	t.Helper()
	require.NoError(t, f.loop.Run(memory.WithSystemApproval(context.Background(), "test")))
}

func (f *declineFixture) final(t *testing.T) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, f.client.Get(context.Background(), client.ObjectKey{Namespace: gateNS, Name: gateName}, &got))
	return &got
}

func (f *declineFixture) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.badges...)
}

// The plain case: the agent bypasses its trigger requirement and parks. The
// session ends Idle reading "couldn't finish", with the reason.
func TestTriggerDecline_ParksShowingCouldNotFinish(t *testing.T) {
	f := newDeclineFixture(t, []llmfake.Step{{Resp: completeTurn("tu_done", declineBypass)}}, nil)
	f.run(t)

	got := f.final(t)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseIdle, got.Status.Phase)
	assert.Equal(t, &spiceboxv1alpha1.PinnedMessageStatus{
		Badge:  spiceboxv1alpha1.OpeningBadgeCouldNotFinish,
		Reason: "Skipped: opened by an automation account",
	}, got.Status.PinnedMessage)
}

// A stop-reason advisory voids the turn's agent_work_complete, so the agent
// keeps working: the decline it just recorded must not show over that work.
// The first projection the run writes is therefore in_progress, and the
// decline only lands when the agent bypasses again and the round really ends.
func TestTriggerDecline_AdvisoryVoidedBypassDoesNotShow(t *testing.T) {
	truncated := completeTurn("tu_trunc", declineBypass)
	truncated.StopReason = "max_tokens"
	f := newDeclineFixture(t, []llmfake.Step{
		{Resp: truncated},
		{Resp: completeTurn("tu_done", declineBypass)},
	}, nil)
	f.run(t)

	require.Len(t, f.provider.Requests(), 2, "fixture: the advisory must give the agent a second turn")
	assert.Equal(t, []string{
		string(spiceboxv1alpha1.OpeningBadgeInProgress),
		string(spiceboxv1alpha1.OpeningBadgeCouldNotFinish),
	}, f.seen(), "the voided decline must never be projected; the real one must")
}

// A message queued behind agent_work_complete opens a new round in the same
// runner process. The previous round's decline is cleared as that round starts,
// so a reader sees "in progress" during the new work rather than the old
// "couldn't finish" and reason.
func TestTriggerDecline_QueuedInboundStartsANewRound(t *testing.T) {
	var f *declineFixture
	var once sync.Once
	f = newDeclineFixture(t, []llmfake.Step{
		{Resp: completeTurn("tu_done", declineBypass)},
		{Resp: completeTurn("tu_done_2", `,"bypass_reason":"Still an automation account"`)},
	}, func(ctx context.Context) {
		// Lands while the first round's agent_work_complete runs, so the
		// work-complete drain finds it held and continues the loop.
		once.Do(func() {
			require.NoError(t, f.loop.Memory.Append(memory.WithSystemApproval(ctx, "test"), memory.Turn{
				Index: 1000, Role: "inbox", CreatedAt: time.Now().UTC(),
				Content: []memory.ContentBlock{{Type: "text", Text: "a new push"}},
			}))
		})
	})
	f.run(t)

	require.Len(t, f.provider.Requests(), 2, "fixture: the queued inbound must open a second round")
	assert.Equal(t, []string{
		string(spiceboxv1alpha1.OpeningBadgeCouldNotFinish),
		string(spiceboxv1alpha1.OpeningBadgeInProgress),
		string(spiceboxv1alpha1.OpeningBadgeCouldNotFinish),
	}, f.seen(), "the second round must start back at in_progress")
	assert.Equal(t, "Still an automation account", f.final(t).Status.PinnedMessage.Reason,
		"the reason shown is the latest round's")
}
