package subagentrequest

// Delegation from a goal run: an unattended run delegates as its agent does
// elsewhere, but only to an agent whose gates are as strict as the goal's own,
// never in attended mode (nobody is there), and never to an agent that would
// act as a person (a run has no person behind it).

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
	// The budget the run's runner enforces: here the approved one, unclamped.
	s.Status.EffectiveSettings = &v1.EffectiveSettings{Budget: *s.Spec.Budget}
	now := metav1.Now()
	s.Status.StartedAt = &now
	return s
}

func TestReconcile_GoalRunDelegation(t *testing.T) {
	cases := []struct {
		name       string
		parent     func(t *testing.T) *v1.AgentSession
		child      func(t *testing.T) *v1.AgentClass
		extra      func(t *testing.T) []client.Object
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
			name:      "goal run, attended mode: Denied/GoalRunModeRefused (a run waits for its child to finish)",
			parent:    func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child:     func(t *testing.T) *v1.AgentClass { return gatedChildClass(t, "demo-researcher") },
			mode:      v1.SubagentModeAttended,
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunModeRefused",
		},
		{
			name:      "goal run, chat mode: Denied/GoalRunModeRefused (a run waits for its child to finish)",
			parent:    func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child:     func(t *testing.T) *v1.AgentClass { return gatedChildClass(t, "demo-researcher") },
			mode:      v1.SubagentModeChat,
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunModeRefused",
		},
		{
			name:      "goal run, task mode: Denied/GoalRunModeRefused (a run waits for its child to finish)",
			parent:    func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child:     func(t *testing.T) *v1.AgentClass { return gatedChildClass(t, "demo-researcher") },
			mode:      v1.SubagentModeTask,
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunModeRefused",
		},
		{
			name: "a goal run's child delegating again: Denied/GoalRunNestedDelegationRefused",
			parent: func(t *testing.T) *v1.AgentSession {
				s := parentSession(t, "run-1", "demo-lead")
				s.Spec.Parent = &v1.NamespacedRef{Namespace: "ns", Name: "the-run"}
				return s
			},
			extra:     func(t *testing.T) []client.Object { return []client.Object{goalRunSession(t, "the-run", "demo-lead")} },
			child:     func(t *testing.T) *v1.AgentClass { return gatedChildClass(t, "demo-researcher") },
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunNestedDelegationRefused",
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
			name:   "goal run, child whose ownerCeiling is fixed: Denied/GoalRunChildNotGated (the managers could not own it)",
			parent: func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child: func(t *testing.T) *v1.AgentClass {
				ac := gatedChildClass(t, "demo-researcher")
				ac.Spec.Authz.OwnerCeiling = &v1.OwnerCeiling{Fixed: "group:admins#member"}
				return ac
			},
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunChildNotGated", wantDeterm: "(fixed) would override",
		},
		{
			name:   "goal run, child whose ownerCeiling is starterOnly: Denied/GoalRunChildNotGated (a run has no starter)",
			parent: func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child: func(t *testing.T) *v1.AgentClass {
				ac := gatedChildClass(t, "demo-researcher")
				ac.Spec.Authz.OwnerCeiling = &v1.OwnerCeiling{StarterOnly: true}
				return ac
			},
			wantPhase: v1.SubagentRequestPhaseDenied, wantReason: "GoalRunChildNotGated", wantDeterm: "(starterOnly) would override",
		},
		{
			name:   "goal run, child with an empty ownerCeiling: Running",
			parent: func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child: func(t *testing.T) *v1.AgentClass {
				ac := gatedChildClass(t, "demo-researcher")
				ac.Spec.Authz.OwnerCeiling = &v1.OwnerCeiling{}
				return ac
			},
			wantPhase: v1.SubagentRequestPhaseRunning,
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
			pc.Spec.SubagentModes = map[string][]string{"demo-researcher": {v1.SubagentModeAttended, v1.SubagentModeChat, v1.SubagentModeTask}}
			objs := []client.Object{pc, tc.child(t), tc.parent(t), requestWithMode(t, "req-run", "run-1", "demo-researcher", tc.mode)}
			if tc.extra != nil {
				objs = append(objs, tc.extra(t)...)
			}
			r, c := newReconciler(t, objs...)

			reconcileOnce(t, r, "req-run")

			var got v1.SubagentRequest
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "determination: %s", got.Status.Determination)
			assert.Equal(t, tc.wantReason, got.Status.FailureReason)
			if tc.wantDeterm != "" {
				assert.Contains(t, got.Status.Determination, tc.wantDeterm)
			}
			var sessions v1.AgentSessionList
			require.NoError(t, c.List(context.Background(), &sessions))
			if tc.wantPhase == v1.SubagentRequestPhaseDenied {
				assert.Nil(t, got.Status.ChildRef, "a denied delegation names no child")
				for _, s := range sessions.Items {
					assert.NotEqual(t, "req-run-child", s.Name, "a denied delegation creates no child session")
				}
			}
		})
	}
}

func TestReconcile_GoalRunChildBudget(t *testing.T) {
	t.Run("the child starts with half of what the run has left after its reserve, held against the run", func(t *testing.T) {
		// The reviewer's example: a 10-turn run delegating on its third turn.
		// 7 turns are left; the run keeps one to report from, and the child
		// gets half of the other 6.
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
		assert.Equal(t, int32((10-3-1)/2), child.Spec.Budget.MaxTurns, "half of the remaining turns less the one the run keeps")
		assert.Equal(t, int64((7000-2000)/2), child.Spec.Budget.MaxTokens, "half of the remaining tokens less the 2000-token floor")
		assert.LessOrEqual(t, child.Spec.Budget.MaxDuration.Duration, 120*time.Second, "remaining run time less the one-minute floor")
		assert.Greater(t, child.Spec.Budget.MaxDuration.Duration, 110*time.Second)
		assert.Equal(t, child.Spec.Budget, got.Status.AllottedBudget, "the allotment is recorded for later siblings")
		assert.Equal(t, "run-1", child.Annotations[v1.AnnotationGoalRunChild], "the child is marked as the run's")
		var gotRun v1.AgentSession
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "run-1"}, &gotRun))
		assert.Equal(t, []v1.OutstandingAllotment{{Request: "req-run", Budget: *child.Spec.Budget}}, gotRun.Status.OutstandingAllotments,
			"the share is held against the run from admission")
	})
	t.Run("a run that has used its limits: Denied/GoalRunBudgetExhausted, no child", func(t *testing.T) {
		run := goalRunSession(t, "run-1", "demo-lead")
		run.Status.Progress = &v1.AgentSessionProgress{TurnCount: 9} // one left: the run's own reserve
		r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"),
			run, request(t, "req-run", "run-1", "demo-researcher"))

		reconcileOnce(t, r, "req-run")

		var got v1.SubagentRequest
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
		assert.Equal(t, v1.SubagentRequestPhaseDenied, got.Status.Phase)
		assert.Equal(t, "GoalRunBudgetExhausted", got.Status.FailureReason)
		assert.Contains(t, got.Status.Determination, "after the reserve the run keeps")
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

// A sibling's allotment is read past the cache: right after one delegation
// starts, the cache may not yet show what it was allotted, and a second
// delegation read from it would be handed the same remainder.
func TestReconcile_GoalRunSiblingAllotmentReadUncached(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	sibling := request(t, "req-first", "run-1", "demo-researcher")
	sibling.Status.Phase = v1.SubagentRequestPhaseRunning
	sibling.Status.AllottedBudget = &v1.BudgetConfig{MaxTurns: 6, MaxTokens: 6000}
	staleSibling := sibling.DeepCopy()
	staleSibling.Status.AllottedBudget = nil // the cache has not caught up

	objs := func(sib *v1.SubagentRequest) []client.Object {
		return []client.Object{parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"),
			run.DeepCopy(), sib, request(t, "req-second", "run-1", "demo-researcher")}
	}
	r, c := newReconciler(t, objs(staleSibling)...)
	_, live := newReconciler(t, objs(sibling)...)
	r.APIReader = live

	reconcileOnce(t, r, "req-second")

	var child v1.AgentSession
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-second-child"}, &child))
	require.NotNil(t, child.Spec.Budget)
	assert.Equal(t, int32((10-6-1+1)/2), child.Spec.Budget.MaxTurns, "the first delegation's 6 turns are held back, and the run's reserve; half the rest, rounded up")
	assert.Equal(t, int64((10000-6000-2000)/2), child.Spec.Budget.MaxTokens)
}

// The controller charges a goal run for its finished child, once, whether or
// not the run was still waiting on it. The runner never charges: it reads the
// total back from the run's status.delegatedUsage.
func TestReconcile_GoalRunChildIsChargedOnce(t *testing.T) {
	usage := v1.AgentSessionProgress{TurnCount: 4, InputTokens: 3000, OutputTokens: 500}
	succeeded := v1.AgentSessionStatus{Phase: v1.AgentSessionPhaseSucceeded, Result: &v1.AgentResult{Summary: "done"}, Progress: usage.DeepCopy()}
	cases := []struct {
		name        string
		parent      func(t *testing.T) *v1.AgentSession // nil: the run is gone
		child       v1.AgentSessionStatus
		wantPhase   string
		wantCharges []v1.DelegatedUsageCharge
		wantMarker  bool
	}{
		{
			name: "a child that finishes after the run's delegate call timed out: its held allotment becomes its charge, once",
			parent: func(t *testing.T) *v1.AgentSession {
				s := goalRunSession(t, "run-1", "demo-lead")
				s.Status.OutstandingAllotments = []v1.OutstandingAllotment{{Request: "req-u", Budget: v1.BudgetConfig{MaxTurns: 6, MaxTokens: 6000}}}
				return s
			},
			child:       succeeded,
			wantPhase:   v1.SubagentRequestPhaseSucceeded,
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-u", Usage: usage}},
			wantMarker:  true,
		},
		{
			name:   "a failed child: charged too, the work was spent either way",
			parent: func(t *testing.T) *v1.AgentSession { return goalRunSession(t, "run-1", "demo-lead") },
			child: v1.AgentSessionStatus{Phase: v1.AgentSessionPhaseFailed, FailureReason: "provider timeout",
				Progress: usage.DeepCopy()},
			wantPhase:   v1.SubagentRequestPhaseFailed,
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-u", Usage: usage}},
			wantMarker:  true,
		},
		{
			name: "the operator restarted after charging the run but before marking the request: not charged again",
			parent: func(t *testing.T) *v1.AgentSession {
				s := goalRunSession(t, "run-1", "demo-lead")
				s.Status.DelegatedUsage = []v1.DelegatedUsageCharge{{Request: "req-u", Usage: usage}}
				return s
			},
			child:       succeeded,
			wantPhase:   v1.SubagentRequestPhaseSucceeded,
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-u", Usage: usage}},
			wantMarker:  true,
		},
		{
			name: "another child already charged: this one is added beside it",
			parent: func(t *testing.T) *v1.AgentSession {
				s := goalRunSession(t, "run-1", "demo-lead")
				s.Status.DelegatedUsage = []v1.DelegatedUsageCharge{{Request: "req-other", Usage: v1.AgentSessionProgress{TurnCount: 1}}}
				return s
			},
			child:     succeeded,
			wantPhase: v1.SubagentRequestPhaseSucceeded,
			wantCharges: []v1.DelegatedUsageCharge{
				{Request: "req-other", Usage: v1.AgentSessionProgress{TurnCount: 1}},
				{Request: "req-u", Usage: usage},
			},
			wantMarker: true,
		},
		{
			name: "a child that vanished before its usage was read: its whole allotment is charged, once, and marked",
			parent: func(t *testing.T) *v1.AgentSession {
				s := goalRunSession(t, "run-1", "demo-lead")
				s.Status.OutstandingAllotments = []v1.OutstandingAllotment{{Request: "req-u", Budget: v1.BudgetConfig{MaxTurns: 6, MaxTokens: 6000}}}
				return s
			},
			wantPhase:   v1.SubagentRequestPhaseFailed,
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-u", Usage: v1.AgentSessionProgress{TurnCount: 6, InputTokens: 6000}}},
			wantMarker:  true,
		},
		{
			name:      "an ordinary session's child: not charged, not marked",
			parent:    func(t *testing.T) *v1.AgentSession { return parentSession(t, "run-1", "demo-lead") },
			child:     succeeded,
			wantPhase: v1.SubagentRequestPhaseSucceeded,
		},
		{
			name:      "the run is gone: nothing to charge, the request still resolves",
			child:     succeeded,
			wantPhase: v1.SubagentRequestPhaseSucceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{requestWithChild(t, "req-u", "run-1", "demo-researcher", "req-u-child")}
			if tc.child.Phase != "" {
				objs = append(objs, childSession(t, "req-u-child", "demo-researcher", tc.child))
			}
			if tc.parent != nil {
				objs = append(objs, tc.parent(t))
			}
			r, c := newReconciler(t, objs...)

			// Twice: the second pass is a resolved request's reclaim path,
			// and must not charge again.
			reconcileOnce(t, r, "req-u")
			reconcileOnce(t, r, "req-u")

			var got v1.SubagentRequest
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-u"}, &got))
			assert.Equal(t, tc.wantPhase, got.Status.Phase)
			assert.Equal(t, tc.wantMarker, got.Status.ChargedToParent)
			if tc.parent == nil {
				return
			}
			var run v1.AgentSession
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "run-1"}, &run))
			assert.Equal(t, tc.wantCharges, run.Status.DelegatedUsage)
			assert.Empty(t, run.Status.OutstandingAllotments, "a resolved request holds nothing against the run")
		})
	}
}

// Two delegations made in one turn, where the first child finishes before the
// second request is reconciled. The second child's share counts the first
// child's real usage once (from the run's charge), not its allotment, and
// not the whole remainder as though the first had spent nothing.
func TestReconcile_GoalRunTwoDelegationsInOneTurn(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	run.Status.Progress = &v1.AgentSessionProgress{TurnCount: 3}
	r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"), run,
		request(t, "req-a", "run-1", "demo-researcher"), request(t, "req-b", "run-1", "demo-researcher"))
	ctx := context.Background()

	reconcileOnce(t, r, "req-a")
	var childA v1.AgentSession
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "req-a-child"}, &childA))
	require.NotNil(t, childA.Spec.Budget)
	require.Equal(t, int32((10-3-1)/2), childA.Spec.Budget.MaxTurns)

	// The first child finishes having used 2 turns and 1500 tokens, and its
	// request is resolved (and the run charged) before the second is read.
	childA.Status = v1.AgentSessionStatus{Phase: v1.AgentSessionPhaseSucceeded, Result: &v1.AgentResult{Summary: "done"},
		Progress: &v1.AgentSessionProgress{TurnCount: 2, InputTokens: 1000, OutputTokens: 500}}
	require.NoError(t, c.Status().Update(ctx, &childA))
	reconcileOnce(t, r, "req-a")

	reconcileOnce(t, r, "req-b")

	var childB v1.AgentSession
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "req-b-child"}, &childB))
	require.NotNil(t, childB.Spec.Budget)
	assert.Equal(t, int32((10-3-2-1)/2), childB.Spec.Budget.MaxTurns, "the first child's 2 turns counted once, not its allotment")
	assert.Equal(t, int64((10000-1500-2000)/2), childB.Spec.Budget.MaxTokens, "the first child's 1500 tokens counted once")
	var got v1.AgentSession
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "run-1"}, &got))
	assert.Len(t, got.Status.DelegatedUsage, 1, "the first child is charged once")
	require.Len(t, got.Status.OutstandingAllotments, 1, "only the second child is still held")
	assert.Equal(t, "req-b", got.Status.OutstandingAllotments[0].Request)
	assert.Equal(t, int32(3), got.Status.Progress.TurnCount, "the run's own usage is left alone")
}

// Delegations from one run stay parallel: each child gets half of what is
// left after the run's reserve (rounded up), counting the allotments its
// running siblings hold, until nothing is left.
func TestReconcile_GoalRunSecondDelegationWhileFirstRuns(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	run.Status.Progress = &v1.AgentSessionProgress{TurnCount: 3}
	r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"), run,
		request(t, "req-a", "run-1", "demo-researcher"), request(t, "req-b", "run-1", "demo-researcher"),
		request(t, "req-c", "run-1", "demo-researcher"), request(t, "req-d", "run-1", "demo-researcher"))
	ctx := context.Background()

	// 10 turns, 3 used, 1 kept back: 6 to share. 10000 tokens, 2000 kept back.
	want := []struct {
		request string
		turns   int32
		tokens  int64
	}{
		{"req-a", 3, 4000}, // half of 6; half of 8000
		{"req-b", 2, 2000}, // half of 3, rounded up; half of (6000 less 2000)
		{"req-c", 1, 1000}, // half of 1, rounded up; half of (4000 less 2000)
	}
	for _, w := range want {
		reconcileOnce(t, r, w.request)
		var child v1.AgentSession
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: w.request + "-child"}, &child), "%s is admitted while the others run", w.request)
		require.NotNil(t, child.Spec.Budget)
		assert.Equal(t, w.turns, child.Spec.Budget.MaxTurns, "%s turns", w.request)
		assert.Equal(t, w.tokens, child.Spec.Budget.MaxTokens, "%s tokens", w.request)
	}

	reconcileOnce(t, r, "req-d")
	var d v1.SubagentRequest
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "req-d"}, &d))
	assert.Equal(t, v1.SubagentRequestPhaseDenied, d.Status.Phase, "nothing is left after the reserve for a fourth")
	assert.Equal(t, "GoalRunBudgetExhausted", d.Status.FailureReason)

	var got v1.AgentSession
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "run-1"}, &got))
	assert.Len(t, got.Status.OutstandingAllotments, 3, "every running child holds its share against the run")
	assert.Equal(t, int32(3+2+1), got.Status.OutstandingTotal().TurnCount)
}

// A goal run whose effective budget is not stamped yet: the delegation
// waits rather than cutting a share from spec.budget.
func TestReconcile_GoalRunEffectiveBudgetUnresolved(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	run.Status.EffectiveSettings = nil
	r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"), run,
		request(t, "req-run", "run-1", "demo-researcher"))

	res := reconcileOnce(t, r, "req-run")

	assert.Positive(t, res.RequeueAfter, "the request is retried")
	var got v1.SubagentRequest
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
	assert.False(t, got.IsTerminal(), "neither admitted nor denied")
	assert.Nil(t, got.Status.ChildRef)
}

// An operator restart after the run's allotment was held but before the
// child was created: the retry creates the child with the held share and
// holds nothing twice.
func TestReconcile_GoalRunAdmissionRetryReusesTheHeldShare(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	held := v1.BudgetConfig{MaxTurns: 2, MaxTokens: 1500}
	run.Status.OutstandingAllotments = []v1.OutstandingAllotment{{Request: "req-run", Budget: held}}
	r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"), run,
		request(t, "req-run", "run-1", "demo-researcher"))

	reconcileOnce(t, r, "req-run")

	var child v1.AgentSession
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run-child"}, &child))
	assert.Equal(t, &held, child.Spec.Budget)
	var got v1.AgentSession
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "run-1"}, &got))
	assert.Equal(t, []v1.OutstandingAllotment{{Request: "req-run", Budget: held}}, got.Status.OutstandingAllotments)
}

// A request whose name already has a charge on the run (an earlier request of
// the same name, since reclaimed) is refused before anything is held: admitted,
// it would find that charge when it settled and never be charged itself.
func TestReconcile_GoalRunRequestNameReusedIsRefused(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	earlier := []v1.DelegatedUsageCharge{{Request: "req-run", Usage: v1.AgentSessionProgress{TurnCount: 2, InputTokens: 900}}}
	run.Status.DelegatedUsage = earlier
	r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"), run,
		request(t, "req-run", "run-1", "demo-researcher"))
	ctx := context.Background()

	reconcileOnce(t, r, "req-run")

	var got v1.SubagentRequest
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
	assert.Equal(t, v1.SubagentRequestPhaseFailed, got.Status.Phase, "retryable: a new delegate call gets a new name")
	assert.Equal(t, "GoalRunRequestNameReused", got.Status.FailureReason)
	assert.False(t, got.Status.ChargedToParent, "the earlier request's charge is not this one's")
	assert.Nil(t, got.Status.ChildRef)
	var child v1.AgentSession
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "req-run-child"}, &child)), "no child is created")
	var gotRun v1.AgentSession
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "run-1"}, &gotRun))
	assert.Equal(t, earlier, gotRun.Status.DelegatedUsage, "the earlier charge is left as it was")
	assert.Empty(t, gotRun.Status.OutstandingAllotments, "nothing is held")
}

// settleGoalRun charges a child that ran, releases a request that never
// started one, and marks only a request whose own charge the run holds.
func TestSettleGoalRun(t *testing.T) {
	held := v1.BudgetConfig{MaxTurns: 4, MaxTokens: 3000}
	heldUsage := v1.AgentSessionProgress{TurnCount: 4, InputTokens: 3000}
	childRef := &v1.NamespacedRef{Namespace: "ns", Name: "req-x-child"}
	cases := []struct {
		name        string
		outstanding []v1.OutstandingAllotment
		charges     []v1.DelegatedUsageCharge
		childRef    *v1.NamespacedRef
		allotted    *v1.BudgetConfig
		wantCharges []v1.DelegatedUsageCharge
		wantMarker  bool
	}{
		{
			name:        "a child that ran and vanished: its held allotment becomes its charge, marked",
			outstanding: []v1.OutstandingAllotment{{Request: "req-x", Budget: held}},
			childRef:    childRef,
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-x", Usage: heldUsage}},
			wantMarker:  true,
		},
		{
			name:        "a vanished child admitted before the run kept books: charged its recorded allotment, marked",
			childRef:    childRef,
			allotted:    &held,
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-x", Usage: heldUsage}},
			wantMarker:  true,
		},
		{
			name:        "a retry after the vanished child's charge was written: not charged again, marked",
			charges:     []v1.DelegatedUsageCharge{{Request: "req-x", Usage: heldUsage}},
			childRef:    childRef,
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-x", Usage: heldUsage}},
			wantMarker:  true,
		},
		{
			name:        "a request that never started a child: its allotment is released, nothing charged, not marked",
			outstanding: []v1.OutstandingAllotment{{Request: "req-x", Budget: held}},
		},
		{
			name:        "a request without a child under a name an earlier request was charged for: not marked",
			charges:     []v1.DelegatedUsageCharge{{Request: "req-x", Usage: heldUsage}},
			wantCharges: []v1.DelegatedUsageCharge{{Request: "req-x", Usage: heldUsage}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := goalRunSession(t, "run-1", "demo-lead")
			run.Status.OutstandingAllotments = tc.outstanding
			run.Status.DelegatedUsage = tc.charges
			r, c := newReconciler(t, run)
			sr := request(t, "req-x", "run-1", "demo-researcher")
			sr.Status.ChildRef = tc.childRef
			sr.Status.AllottedBudget = tc.allotted

			require.NoError(t, r.settleGoalRun(context.Background(), sr))

			assert.Equal(t, tc.wantMarker, sr.Status.ChargedToParent)
			var got v1.AgentSession
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "run-1"}, &got))
			assert.Equal(t, tc.wantCharges, got.Status.DelegatedUsage)
			assert.Empty(t, got.Status.OutstandingAllotments, "a settled request holds nothing against the run")
		})
	}
}

// A goal run's child is held, marked as this request's, and marked as the
// run's, all on the one create: the goal-run allotment brackets it, while the
// plan-gate root and the release come after the create (finishHeldChild).
func TestReconcile_GoalRunChildCarriesTheHoldTheCreatorMarkAndTheRunMark(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	r, c := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"), run,
		request(t, "req-run", "run-1", "demo-researcher"))
	var createdWith map[string]string
	c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if s, ok := obj.(*v1.AgentSession); ok && s.Name == "req-run-child" {
				createdWith = maps.Clone(s.Annotations)
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	r.Client = c

	reconcileOnce(t, r, "req-run")

	require.NotNil(t, createdWith, "the child must be created")
	assert.Equal(t, v1.OperatorStartHoldFor("SubagentRequest", ""), createdWith[v1.AnnotationOperatorStartHold], "held on the create")
	assert.Equal(t, v1.OperatorStartHoldFor("SubagentRequest", ""), createdWith[v1.AnnotationOperatorCreatedBy], "marked as this request's on the create")
	assert.Equal(t, "run-1", createdWith[v1.AnnotationGoalRunChild], "marked as the run's on the create")
	var child v1.AgentSession
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "req-run-child"}, &child))
	_, held := v1.OperatorStartHold(&child)
	assert.False(t, held, "released once finished")
	assert.Equal(t, "run-1", child.Annotations[v1.AnnotationGoalRunChild])
	assert.True(t, v1.CreatedBy(&child, v1.OperatorStartHoldFor("SubagentRequest", "")))
	var gotRun v1.AgentSession
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "run-1"}, &gotRun))
	require.Len(t, gotRun.Status.OutstandingAllotments, 1, "the share is held against the run, once")
}

// A goal run's request whose create finds the child's name taken by a session
// it did not create holds its share first (the share must count from the
// start), then is refused with ChildNameConflict. No child of its own ever
// started, so failing it settles the run's books by releasing the share,
// uncharged.
func TestReconcile_GoalRunChildNameConflictReleasesTheShareUncharged(t *testing.T) {
	run := goalRunSession(t, "run-1", "demo-lead")
	r, base := newReconciler(t, parentClass(t, "demo-lead", "demo-researcher"), gatedChildClass(t, "demo-researcher"), run,
		request(t, "req-run", "run-1", "demo-researcher"))
	heldAtCreate := 0
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if s, ok := obj.(*v1.AgentSession); ok && s.Name == "req-run-child" {
				var live v1.AgentSession
				require.NoError(t, cl.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "run-1"}, &live))
				heldAtCreate = len(live.Status.OutstandingAllotments)
				require.NoError(t, cl.Create(ctx, &v1.AgentSession{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "req-run-child"},
					Spec:       v1.AgentSessionSpec{Class: "demo-researcher", Prompt: v1.PromptSource{Inline: "not yours"}},
				}))
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	r.Client = c
	ctx := context.Background()

	reconcileOnce(t, r, "req-run")

	assert.Equal(t, 1, heldAtCreate, "the share is held before the create")
	var got v1.SubagentRequest
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "req-run"}, &got))
	assert.Equal(t, v1.SubagentRequestPhaseFailed, got.Status.Phase)
	assert.Equal(t, "ChildNameConflict", got.Status.FailureReason)
	assert.Nil(t, got.Status.ChildRef)
	assert.False(t, got.Status.ChargedToParent)
	var gotRun v1.AgentSession
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "run-1"}, &gotRun))
	assert.Empty(t, gotRun.Status.OutstandingAllotments, "the held share is released")
	assert.Empty(t, gotRun.Status.DelegatedUsage, "and nothing is charged")
	var intruder v1.AgentSession
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "req-run-child"}, &intruder))
	assert.NotContains(t, intruder.Annotations, v1.AnnotationGoalRunChild, "the other session is left as it was")
}
