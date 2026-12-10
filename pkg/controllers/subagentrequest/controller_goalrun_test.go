package subagentrequest

// Delegation from a goal run: an unattended run delegates as its agent does
// elsewhere, but only to an agent whose gates are as strict as the goal's own,
// never in attended mode (nobody is there), and never to an agent that would
// act as a person (a run has no person behind it).

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// gatedChildClass meets the goal execution guards.
func gatedChildClass(t *testing.T, name string) *v1.AgentClass {
	t.Helper()
	ac := childClass(t, name)
	requirePlan := true
	ac.Spec.Authz = &v1.AuthzBlock{
		InformationLeakage: &v1.InformationLeakagePolicy{Mode: "enforcing"},
		ToolCalls:          &v1.ToolCallsAuthz{Mode: "enforcing"},
		PlanGate: &v1.PlanGateConfig{
			Mode:        "enforcing",
			RequirePlan: &requirePlan,
			Rendering:   &v1.PlanRendering{},
		},
	}
	return ac
}

// goalRunSession is a parent session that is a goal run with approved bounds.
func goalRunSession(t *testing.T, name, class string) *v1.AgentSession {
	t.Helper()
	s := parentSession(t, name, class)
	s.Spec.GoalExecution = &v1.GoalExecutionReference{GoalID: "g1", OccurrenceID: "o1", GoalRevision: 1, ConsentDigest: "d"}
	s.Spec.Budget = &v1.BudgetConfig{
		MaxTurns: 10, MaxTokens: 10000,
		MaxDuration:       metav1.Duration{Duration: 180 * time.Second},
		SessionExpiration: metav1.Duration{Duration: 180 * time.Second},
	}
	now := metav1.Now()
	s.Status.StartedAt = &now
	return s
}

func TestReconcile_GoalRunDelegation(t *testing.T) {
	cases := []struct {
		name       string
		parent     func(t *testing.T) *v1.AgentSession
		child      func(t *testing.T) *v1.AgentClass
		mode       string
		wantPhase  string
		wantReason string
		wantDeterm string
	}{
		{
			name:      "goal run, gated child, single_turn: Running",
			parent:    func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child:     func(t *testing.T) *v1.AgentClass { return gatedChildClass(t, "demo-researcher") },
			wantPhase: v1.SubagentRequestPhaseRunning,
		},
		{
			name:   "goal run, child with a logging plan gate: Denied/GoalRunChildNotGated",
			parent: func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child: func(t *testing.T) *v1.AgentClass {
				ac := gatedChildClass(t, "demo-researcher")
				ac.Spec.Authz.PlanGate.Mode = "logging"
				return ac
			},
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunChildNotGated", wantDeterm: "enforcing",
		},
		{
			name:   "goal run, child with an unpinned skill: Denied/GoalRunChildNotGated",
			parent: func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child: func(t *testing.T) *v1.AgentClass {
				ac := gatedChildClass(t, "demo-researcher")
				ac.Spec.Skills = []v1.AgentSkill{{Ref: "github.com/o/r//skills/s@main"}}
				return ac
			},
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunChildNotGated", wantDeterm: "pin a commit",
		},
		{
			name:      "goal run, attended mode: Denied/GoalRunAttendedRefused",
			parent:    func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child:     func(t *testing.T) *v1.AgentClass { return gatedChildClass(t, "demo-researcher") },
			mode:      v1.SubagentModeAttended,
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunAttendedRefused",
		},
		{
			name:   "goal run, child that acts as a person: Denied/IdentityWidens",
			parent: func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child: func(t *testing.T) *v1.AgentClass {
				ac := gatedChildClass(t, "demo-researcher")
				ac.Spec.IdentityMode = v1.IdentityModeUserPassthrough
				return ac
			},
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "IdentityWidens",
		},
		{
			name:      "control: an ordinary session still delegates to an ungated child",
			parent:    func(t *testing.T) *v1.AgentSession { return parentSession(t, "run-1", "demo-lead") },
			child:     func(t *testing.T) *v1.AgentClass { return childClass(t, "demo-researcher") },
			wantPhase: v1.SubagentRequestPhaseRunning,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pc := parentClass(t, "demo-lead", "demo-researcher")
			pc.Spec.SubagentModes = map[string][]string{"demo-researcher": {v1.SubagentModeAttended}}
			objs := []client.Object{pc, tc.child(t), tc.parent(t), requestWithMode(t, "req-run", "run-1", "demo-researcher", tc.mode)}
			r, c := newReconciler(t, objs...)

			reconcileOnce(t, r, "req-run")

			var got v1.SubagentRequest
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "determination: %s", got.Status.Determination)
			assert.Equal(t, tc.wantReason, got.Status.FailureReason)
			if tc.wantDeterm != "" {
				assert.Contains(t, got.Status.Determination, tc.wantDeterm)
			}
			if tc.wantPhase == v1.SubagentRequestPhaseDenied {
				assert.Nil(t, got.Status.ChildRef, "a denied delegation names no child")
			}
		})
	}
}

func TestReconcile_GoalRunChildBudget(t *testing.T) {
	t.Run("the child starts with what the run has left, and the request records it", func(t *testing.T) {
		run := goalRunSession(t, "run-1", "demo-lead")
		run.Status.Progress = &v1.AgentSessionProgress{TurnCount: 3, InputTokens: 2000, OutputTokens: 1000}
		r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"),
			run, request(t, "req-run", "run-1", "demo-researcher"))

		reconcileOnce(t, r, "req-run")

		var got v1.SubagentRequest
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
		require.Equal(t, v1.SubagentRequestPhaseRunning, got.Status.Phase, "determination: %s", got.Status.Determination)
		var child v1.AgentSession
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run-child"}, &child))
		require.NotNil(t, child.Spec.Budget)
		assert.Equal(t, int32(7), child.Spec.Budget.MaxTurns)
		assert.Equal(t, int64(7000), child.Spec.Budget.MaxTokens)
		assert.LessOrEqual(t, child.Spec.Budget.MaxDuration.Duration, 180*time.Second)
		assert.Greater(t, child.Spec.Budget.MaxDuration.Duration, 170*time.Second)
		assert.Equal(t, child.Spec.Budget, got.Status.AllottedBudget, "the allotment is recorded for later siblings")
	})
	t.Run("a run that has used its limits: Denied/GoalRunBudgetExhausted, no child", func(t *testing.T) {
		run := goalRunSession(t, "run-1", "demo-lead")
		run.Status.Progress = &v1.AgentSessionProgress{TurnCount: 10}
		r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"),
			run, request(t, "req-run", "run-1", "demo-researcher"))

		reconcileOnce(t, r, "req-run")

		var got v1.SubagentRequest
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
		assert.Equal(t, v1.SubagentRequestPhaseDenied, got.Status.Phase)
		assert.Equal(t, "GoalRunBudgetExhausted", got.Status.FailureReason)
		assert.Nil(t, got.Status.ChildRef)
	})
	t.Run("control: an ordinary session's child gets no budget from its parent", func(t *testing.T) {
		r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), childClass(t, "demo-researcher"),
			parentSession(t, "run-1", "demo-lead"), request(t, "req-run", "run-1", "demo-researcher"))

		reconcileOnce(t, r, "req-run")

		var child v1.AgentSession
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run-child"}, &child))
		assert.Nil(t, child.Spec.Budget)
	})
}

func TestReconcile_FinishedChildUsageIsRecorded(t *testing.T) {
	usage := &v1.AgentSessionProgress{TurnCount: 4, InputTokens: 3000, OutputTokens: 500}
	cases := []struct {
		name   string
		status v1.AgentSessionStatus
	}{
		{"succeeded child: its usage is on the request", v1.AgentSessionStatus{
			Phase: v1.AgentSessionPhaseSucceeded, Result: &v1.AgentResult{Summary: "done"}, Progress: usage}},
		{"failed child: its usage is on the request too", v1.AgentSessionStatus{
			Phase: v1.AgentSessionPhaseFailed, FailureReason: "provider timeout", Progress: usage}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sr := requestWithChild(t, "req-u", "demo-parent", "demo-coder", "req-u-child")
			r, c := newReconciler(t, sr, childSession(t, "req-u-child", "demo-coder", tc.status))

			reconcileOnce(t, r, "req-u")

			var got v1.SubagentRequest
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-u"}, &got))
			require.True(t, got.IsTerminal())
			assert.Equal(t, usage, got.Status.ChildUsage)
		})
	}
}
