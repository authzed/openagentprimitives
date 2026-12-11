package runner_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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

// childFinishesTool stands in for a delegate call: while it runs, the
// SubagentRequest controller charges the finished child's usage to the run's
// status, as it does whether or not the run is still waiting.
type childFinishesTool struct {
	c       client.Client
	key     client.ObjectKey
	request string
	turns   int32
}

func (childFinishesTool) Name() string                 { return "delegate_stand_in" }
func (childFinishesTool) Kind() tool.Kind              { return tool.KindMCP }
func (childFinishesTool) Description() string          { return "" }
func (childFinishesTool) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (childFinishesTool) Permission() authz.Permission {
	return authz.Permission{StateImpact: authz.Stateless}
}
func (childFinishesTool) PermissionVariants() []authz.PermissionVariant { return nil }
func (d childFinishesTool) Execute(ctx context.Context, _ json.RawMessage, _ *tool.SessionContext) (tool.Result, error) {
	var s spiceboxv1alpha1.AgentSession
	if err := d.c.Get(ctx, d.key, &s); err != nil {
		return tool.Result{}, err
	}
	s.Status.DelegatedUsage = append(s.Status.DelegatedUsage, spiceboxv1alpha1.DelegatedUsageCharge{
		Request: d.request, Usage: spiceboxv1alpha1.AgentSessionProgress{TurnCount: d.turns},
	})
	if err := d.c.Status().Update(ctx, &s); err != nil {
		return tool.Result{}, err
	}
	return tool.Result{Content: "the child finished"}, nil
}

// goalRunLoop is a loop over a goal run whose status already carries charges,
// reading them through the same reader production wires.
func goalRunLoop(t *testing.T, script []llmfake.Step, maxTurns int32, charges ...spiceboxv1alpha1.DelegatedUsageCharge) (*runner.Loop, client.Client) {
	t.Helper()
	l, _, _, _ := newLoopFixture(t, script)
	run := &spiceboxv1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "default", Generation: 1},
		Spec:       spiceboxv1alpha1.AgentSessionSpec{GoalExecution: &spiceboxv1alpha1.GoalExecutionReference{GoalID: "g"}},
		Status:     spiceboxv1alpha1.AgentSessionStatus{DelegatedUsage: charges},
	}
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(run).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).Build()
	l.Status = runner.NewStatusPatcher(c, client.ObjectKeyFromObject(run))
	l.DelegatedUsage = runner.GoalRunDelegatedUsage(run, l.Status)
	l.Tools = append(meta.Load(), quickTool{})
	l.Budget = runner.NewBudget(spiceboxv1alpha1.BudgetConfig{
		MaxTurns: maxTurns, MaxTokens: 1_000_000, MaxDuration: metav1.Duration{Duration: time.Hour},
	}, nil, time.Time{})
	return l, c
}

func charge(request string, turns int32) spiceboxv1alpha1.DelegatedUsageCharge {
	return spiceboxv1alpha1.DelegatedUsageCharge{Request: request, Usage: spiceboxv1alpha1.AgentSessionProgress{TurnCount: turns}}
}

func TestLoop_ChargedDelegatedUsageCountsAgainstTheBudget(t *testing.T) {
	twoTurns := []llmfake.Step{
		callStep("tu_1", "quick", `{}`),
		callStep("tu_2", "agent_work_complete", `{"summary":"done"}`),
	}
	cases := []struct {
		name       string
		charges    []spiceboxv1alpha1.DelegatedUsageCharge
		wantFailed bool
	}{
		{"nothing charged: the round runs to completion", nil, false},
		{"a child charged 5 turns on a 6-turn budget: the second turn is refused", []spiceboxv1alpha1.DelegatedUsageCharge{charge("req-1", 5)}, true},
		{"a child charged 3 turns on a 6-turn budget: the round still completes", []spiceboxv1alpha1.DelegatedUsageCharge{charge("req-1", 3)}, false},
		{"two children's charges are summed", []spiceboxv1alpha1.DelegatedUsageCharge{charge("req-1", 3), charge("req-2", 2)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := goalRunLoop(t, twoTurns, 6, tc.charges...)

			ctx := memory.WithSystemApproval(context.Background(), "test")
			require.NoError(t, l.Run(ctx))

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, l.Status.Get(ctx, &got))
			if tc.wantFailed {
				assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the run's budget includes what its children were charged")
			} else {
				assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
			}
			require.NotNil(t, got.Status.Progress)
			assert.LessOrEqual(t, got.Status.Progress.TurnCount, int32(2), "status.progress stays the run's own usage; the charge is not folded in")
		})
	}
}

// The reviewer's example: a 10-turn run delegates on its third turn. Without
// a reserve the child is given all 7 turns left and, spending them, leaves the
// run failing its own budget check straight after the delegate call. With the
// one-turn reserve (the child is given 6) the run still takes its fourth turn
// and reports.
func TestLoop_ReserveLetsTheRunReportAfterItsChildSpendsEverything(t *testing.T) {
	cases := []struct {
		name       string
		childTurns int32
		wantPhase  string
	}{
		{"the child spends the 6 turns it was given: the run reports", 6, spiceboxv1alpha1.AgentSessionPhaseSucceeded},
		{"control, no reserve: the child spends all 7 and the run fails", 7, spiceboxv1alpha1.AgentSessionPhaseFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, c := goalRunLoop(t, []llmfake.Step{
				callStep("tu_1", "quick", `{}`),
				callStep("tu_2", "quick", `{}`),
				callStep("tu_3", "delegate_stand_in", `{}`),
				callStep("tu_4", "agent_work_complete", `{"summary":"done"}`),
			}, 10)
			l.Tools = append(l.Tools, childFinishesTool{c: c, key: client.ObjectKey{Namespace: "default", Name: "s1"}, request: "req-1", turns: tc.childTurns})

			ctx := memory.WithSystemApproval(context.Background(), "test")
			require.NoError(t, l.Run(ctx))

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, l.Status.Get(ctx, &got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "failure: %s", got.Status.FailureReason)
		})
	}
}

func TestGoalRunDelegatedUsage(t *testing.T) {
	st := runner.LocalStatusPatcher()
	assert.Nil(t, runner.GoalRunDelegatedUsage(&spiceboxv1alpha1.AgentSession{}, st),
		"an ordinary session's children are not charged to it")
	run := &spiceboxv1alpha1.AgentSession{Spec: spiceboxv1alpha1.AgentSessionSpec{
		GoalExecution: &spiceboxv1alpha1.GoalExecutionReference{GoalID: "g"},
	}}
	assert.NotNil(t, runner.GoalRunDelegatedUsage(run, st), "a goal run reads what its children were charged")
}

// A restarted runner reads the same total: the charge lives on the run's
// status, not in the process, so reading it again does not add it again.
func TestStatusPatcher_DelegatedUsageReadsTheSameTotalEveryTime(t *testing.T) {
	l, _ := goalRunLoop(t, nil, 10, charge("req-1", 4), charge("req-2", 1))
	for range 3 {
		got, err := l.DelegatedUsage(context.Background())
		require.NoError(t, err)
		assert.Equal(t, int32(5), got.TurnCount)
	}
}
