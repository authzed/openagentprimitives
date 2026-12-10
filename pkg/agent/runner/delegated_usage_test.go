package runner_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	llmfake "github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

// quickTool returns at once; it gives the scripted model something to call
// that keeps the round going without ending it.
type quickTool struct{}

func (quickTool) Name() string                                  { return "quick" }
func (quickTool) Kind() tool.Kind                               { return tool.KindMCP }
func (quickTool) Description() string                           { return "" }
func (quickTool) InputSchema() json.RawMessage                  { return json.RawMessage(`{}`) }
func (quickTool) Permission() authz.Permission                  { return authz.Permission{StateImpact: authz.Stateless} }
func (quickTool) PermissionVariants() []authz.PermissionVariant { return nil }
func (quickTool) Execute(context.Context, json.RawMessage, *tool.SessionContext) (tool.Result, error) {
	return tool.Result{Content: "ok"}, nil
}

func TestLoop_DelegatedUsageCountsAgainstTheBudget(t *testing.T) {
	cases := []struct {
		name       string
		charges    []string // request names charged 5 turns each
		wantFailed bool
	}{
		{"no charge: the round runs to completion", nil, false},
		{"a child's 5 turns on a 6-turn budget: the second turn is refused", []string{"req-1"}, true},
		{"the same request charged twice counts once", []string{"req-1", "req-1"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _, _, _ := newLoopFixture(t, []llmfake.Step{
				callStep("tu_1", "quick", `{}`),
				callStep("tu_2", "agent_work_complete", `{"summary":"done"}`),
			})
			l.Tools = append(meta.Load(), quickTool{})
			l.Budget = runner.NewBudget(spiceboxv1alpha1.BudgetConfig{
				MaxTurns: 6, MaxTokens: 1_000_000, MaxDuration: metav1.Duration{Duration: time.Hour},
			}, nil, time.Time{})
			for _, req := range tc.charges {
				l.ChargeDelegatedUsage(req, spiceboxv1alpha1.AgentSessionProgress{TurnCount: 5})
			}

			ctx := memory.WithSystemApproval(context.Background(), "test")
			require.NoError(t, l.Run(ctx))

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, l.Status.Get(ctx, &got))
			if tc.wantFailed {
				assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the run's budget includes what its child spent")
			} else {
				assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
			}
		})
	}
}

func TestGoalRunChargeHook(t *testing.T) {
	var loop *runner.Loop
	assert.Nil(t, runner.GoalRunChargeHook(&spiceboxv1alpha1.AgentSession{}, &loop),
		"an ordinary session's children are not charged to it")

	run := &spiceboxv1alpha1.AgentSession{Spec: spiceboxv1alpha1.AgentSessionSpec{
		GoalExecution: &spiceboxv1alpha1.GoalExecutionReference{GoalID: "g"},
	}}
	hook := runner.GoalRunChargeHook(run, &loop)
	require.NotNil(t, hook, "a goal run's children are charged to it")

	l, _, _, _ := newLoopFixture(t, []llmfake.Step{
		callStep("tu_1", "quick", `{}`),
		callStep("tu_2", "agent_work_complete", `{"summary":"done"}`),
	})
	l.Tools = append(meta.Load(), quickTool{})
	l.Budget = runner.NewBudget(spiceboxv1alpha1.BudgetConfig{
		MaxTurns: 6, MaxTokens: 1_000_000, MaxDuration: metav1.Duration{Duration: time.Hour},
	}, nil, time.Time{})
	loop = l // set after the hook was built, as the wiring sites do
	hook("req-1", spiceboxv1alpha1.AgentSessionProgress{TurnCount: 5})

	ctx := memory.WithSystemApproval(context.Background(), "test")
	require.NoError(t, l.Run(ctx))
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, l.Status.Get(ctx, &got))
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the hook charged the loop it was given")
}
