package runner_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmfake "github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

// unstoppableTool blocks until released and cannot be cancelled, standing in
// for any tool a stop must let finish (a stateful one behaves the same way;
// this fixture has no authorization wiring to run one).
type unstoppableTool struct {
	name    string
	started chan struct{}
	release chan struct{}
}

func (u *unstoppableTool) Name() string                 { return u.name }
func (u *unstoppableTool) Kind() tool.Kind              { return tool.KindMCP }
func (u *unstoppableTool) Description() string          { return "" }
func (u *unstoppableTool) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (u *unstoppableTool) Permission() authz.Permission {
	return authz.Permission{StateImpact: authz.Stateless}
}
func (u *unstoppableTool) PermissionVariants() []authz.PermissionVariant { return nil }
func (u *unstoppableTool) Execute(ctx context.Context, _ json.RawMessage, _ *tool.SessionContext) (tool.Result, error) {
	close(u.started)
	<-u.release
	if ctx.Err() != nil {
		return tool.Result{Content: "cut off", IsError: true}, ctx.Err()
	}
	return tool.Result{Content: "finished its work"}, nil
}

// stopOutcome is what every stop test checks once Run returns: the session is
// Idle, the transcript ends with the agent's stopped turn, the stop phrase is
// in it, and the channel was told who stopped it.
func assertStopped(t *testing.T, l *runner.Loop, store interface {
	ReadAll(context.Context) ([]memory.Turn, error)
}, stopped []runner.StopRequest) []memory.Turn {
	t.Helper()
	ctx := memory.WithSystemApproval(context.Background(), "test")
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, l.Status.Get(ctx, &got))
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseIdle, got.Status.Phase, "a stopped session waits for the next message")

	all, err := store.ReadAll(ctx)
	require.NoError(t, err)
	var last memory.Turn
	for _, tn := range all {
		if tn.Role != "inbox" && tn.Role != "inbox_done" && tn.Index >= last.Index {
			last = tn
		}
	}
	require.Equal(t, "assistant", last.Role, "the transcript ends with the agent's own turn, so a stray resume parks")
	require.NotEmpty(t, last.Content)
	assert.Contains(t, last.Content[0].Text, "asked me to")

	require.Len(t, stopped, 1, "the channel is told once")
	assert.Equal(t, "stop-1", stopped[0].RequestID)
	assert.Equal(t, "<@U1>", stopped[0].RequesterMention)
	return all
}

func recordStopped(l *runner.Loop) *[]runner.StopRequest {
	var mu sync.Mutex
	var got []runner.StopRequest
	l.Stopped = func(_ context.Context, req runner.StopRequest) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, req)
	}
	return &got
}

func queueStopPhrase(t *testing.T, store interface {
	Append(context.Context, memory.Turn) error
}) {
	t.Helper()
	ctx := memory.WithSystemApproval(context.Background(), "test")
	require.NoError(t, store.Append(ctx, memory.Turn{
		Index: 99, Role: "inbox", Content: []memory.ContentBlock{{Type: "text", Text: "stop"}},
	}))
}

var stopReq = runner.StopRequest{RequestID: "stop-1", RequesterMention: "<@U1>"}

func TestLoop_Stop_DuringModelCall_EndsTheRoundWithoutAnotherCall(t *testing.T) {
	prov := &interruptibleProvider{
		sending: make(chan struct{}),
		// Would be answered only if the stop failed to end the round.
		then: []llmfake.Step{callStep("tu_2", "agent_work_complete", `{"summary":"kept going"}`)},
	}
	l, _, store := newLoopFixtureWithProvider(t, prov)
	l.ChannelAttached = true
	stopped := recordStopped(l)

	ctx := memory.WithSystemApproval(context.Background(), "test")
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	<-prov.sending
	queueStopPhrase(t, store)
	l.Stop(context.Background(), stopReq)
	require.NoError(t, <-done)

	assertStopped(t, l, store, *stopped)
	assert.Contains(t, userTexts(t, store), "stop", "the stop phrase is recorded for the next turn to read")
	prov.mu.Lock()
	defer prov.mu.Unlock()
	assert.Equal(t, 1, prov.calls, "no model call after the stop")
}

func TestLoop_Stop_DuringCancellableTool_CancelsItAndStops(t *testing.T) {
	tl := &blockingCancellableTool{name: "slow_read", started: make(chan struct{})}
	l, _, _, store := newLoopFixture(t, []llmfake.Step{
		callStep("tu_1", "slow_read", `{}`),
		callStep("tu_2", "agent_work_complete", `{"summary":"kept going"}`),
	})
	l.ChannelAttached = true
	l.Tools = append(meta.Load(), tl)
	stopped := recordStopped(l)

	ctx := memory.WithSystemApproval(context.Background(), "test")
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	<-tl.started
	queueStopPhrase(t, store)
	l.Stop(context.Background(), stopReq)
	require.NoError(t, <-done)

	all := assertStopped(t, l, store, *stopped)
	for _, tn := range all {
		for _, b := range tn.Content {
			if b.Type == "tool_use" && b.ToolUse != nil {
				assert.NotEqual(t, "agent_work_complete", b.ToolUse.Name, "the model was not called again after the stop")
			}
		}
	}
}

func TestLoop_Stop_DuringUncancellableTool_LetsItFinishThenStops(t *testing.T) {
	tl := &unstoppableTool{name: "apply_change", started: make(chan struct{}), release: make(chan struct{})}
	l, _, _, store := newLoopFixture(t, []llmfake.Step{
		callStep("tu_1", "apply_change", `{}`),
		callStep("tu_2", "agent_work_complete", `{"summary":"kept going"}`),
	})
	l.ChannelAttached = true
	l.Tools = append(meta.Load(), tl)
	stopped := recordStopped(l)

	ctx := memory.WithSystemApproval(context.Background(), "test")
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	<-tl.started
	queueStopPhrase(t, store)
	l.Stop(context.Background(), stopReq)
	close(tl.release) // the tool finishes on its own after the stop arrived
	require.NoError(t, <-done)

	all := assertStopped(t, l, store, *stopped)
	var result *memory.ToolResultBlock
	for _, tn := range all {
		for _, b := range tn.Content {
			if b.Type == "tool_result" && b.ToolResult != nil && b.ToolResult.ToolUseID == "tu_1" {
				result = b.ToolResult
			}
		}
	}
	require.NotNil(t, result, "the tool's result is recorded")
	assert.Contains(t, result.Content, "finished its work", "a tool a stop cannot cancel runs to completion")
}

func TestLoop_Stop_PhraseWrittenLate_StillPlacedBeforeTheStoppedTurn(t *testing.T) {
	prov := &interruptibleProvider{
		sending: make(chan struct{}),
		then:    []llmfake.Step{callStep("tu_2", "agent_work_complete", `{"summary":"kept going"}`)},
	}
	l, _, store := newLoopFixtureWithProvider(t, prov)
	l.ChannelAttached = true
	stopped := recordStopped(l)

	ctx := memory.WithSystemApproval(context.Background(), "test")
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	<-prov.sending
	// The stop reaches the runner before the phrase is readable, as it can
	// when the memory write lags the request.
	l.Stop(context.Background(), stopReq)
	time.Sleep(150 * time.Millisecond)
	queueStopPhrase(t, store)
	require.NoError(t, <-done)

	all := assertStopped(t, l, store, *stopped)
	phraseAt, stoppedAt := -1, -1
	for _, tn := range all {
		if tn.Role == "user" && len(tn.Content) > 0 && tn.Content[0].Text == "stop" {
			phraseAt = tn.Index
		}
		if tn.Role == "assistant" && len(tn.Content) > 0 && strings.Contains(tn.Content[0].Text, "asked me to") {
			stoppedAt = tn.Index
		}
	}
	require.GreaterOrEqual(t, phraseAt, 0, "the late phrase was placed")
	assert.Less(t, phraseAt, stoppedAt, "the phrase comes before the stopped turn, so no later wake answers it")
}
