package subagentrequest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestChildBudgetFromRun(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	// run is a goal run approved for 10 turns, 100k tokens, an hour of run
	// time and two hours on the clock, that has used turns and tokens of its
	// own and started startedAgo.
	run := func(turns int32, tokens int64, startedAgo time.Duration) *v1.AgentSession {
		s := &v1.AgentSession{Spec: v1.AgentSessionSpec{Budget: &v1.BudgetConfig{
			MaxTurns: 10, MaxTokens: 100_000,
			MaxDuration:       metav1.Duration{Duration: time.Hour},
			SessionExpiration: metav1.Duration{Duration: 2 * time.Hour},
		}}}
		started := metav1.NewTime(now.Add(-startedAgo))
		s.Status.StartedAt = &started
		s.Status.Progress = &v1.AgentSessionProgress{TurnCount: turns, InputTokens: tokens / 2, OutputTokens: tokens - tokens/2}
		s.Status.EffectiveSettings = &v1.EffectiveSettings{Budget: *s.Spec.Budget}
		return s
	}
	withRunDuration := func(s *v1.AgentSession, d time.Duration) *v1.AgentSession {
		s.Status.RunDuration = &metav1.Duration{Duration: d}
		return s
	}
	withCharge := func(s *v1.AgentSession, request string, turns int32, tokens int64) *v1.AgentSession {
		s.Status.DelegatedUsage = append(s.Status.DelegatedUsage, v1.DelegatedUsageCharge{
			Request: request, Usage: v1.AgentSessionProgress{TurnCount: turns, InputTokens: tokens},
		})
		return s
	}
	live := func(name string, turns int32, tokens int64) v1.SubagentRequest {
		return v1.SubagentRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1.SubagentRequestStatus{
			Phase:          v1.SubagentRequestPhaseRunning,
			AllottedBudget: &v1.BudgetConfig{MaxTurns: turns, MaxTokens: tokens},
		}}
	}
	finished := func(name string, turns int32, tokens int64, charged bool) v1.SubagentRequest {
		s := live(name, 6, 60_000)
		s.Status.Phase = v1.SubagentRequestPhaseSucceeded
		s.Status.ChildUsage = &v1.AgentSessionProgress{TurnCount: turns, InputTokens: tokens}
		s.Status.ChargedToParent = charged
		return s
	}
	budget := func(turns int32, tokens int64, duration, expiration time.Duration) v1.BudgetConfig {
		return v1.BudgetConfig{MaxTurns: turns, MaxTokens: tokens,
			MaxDuration:       metav1.Duration{Duration: duration},
			SessionExpiration: metav1.Duration{Duration: expiration}}
	}
	withOutstanding := func(s *v1.AgentSession, request string, turns int32, tokens int64) *v1.AgentSession {
		s.Status.OutstandingAllotments = append(s.Status.OutstandingAllotments, v1.OutstandingAllotment{
			Request: request, Budget: v1.BudgetConfig{MaxTurns: turns, MaxTokens: tokens},
		})
		return s
	}
	clamped := func(s *v1.AgentSession, turns int32, tokens int64) *v1.AgentSession {
		s.Status.EffectiveSettings.Budget.MaxTurns = turns
		s.Status.EffectiveSettings.Budget.MaxTokens = tokens
		return s
	}
	cases := []struct {
		name     string
		parent   *v1.AgentSession
		siblings []v1.SubagentRequest
		want     v1.BudgetConfig
		wantErr  error
	}{
		{
			// 7 turns left less 1, halved; 70k tokens less 10%, halved; 50m
			// and 110m less 10%, not split.
			name:   "no siblings: half of what the run has left after its reserve",
			parent: run(3, 30_000, 10*time.Minute),
			want:   budget(3, 31_500, 45*time.Minute, 99*time.Minute),
		},
		{
			name:   "maxDuration counts the run's active run time; sessionExpiration the wall clock",
			parent: withRunDuration(run(3, 30_000, 100*time.Minute), 5*time.Minute),
			want:   budget(3, 31_500, 49*time.Minute+30*time.Second, 18*time.Minute),
		},
		{
			name:   "a small remainder keeps the floors back: 2000 tokens and a minute",
			parent: withRunDuration(run(3, 90_000, 110*time.Minute), 55*time.Minute),
			want:   budget(3, 4_000, 4*time.Minute, 9*time.Minute),
		},
		{
			name:   "the effective budget clamps below spec: the share is cut from the clamped turns (5-3-1=1)",
			parent: clamped(run(3, 3_000, 10*time.Minute), 5, 10_000),
			// 7000 tokens left of the clamped 10000, less the 2000 floor, halved.
			want: budget(1, 2_500, 45*time.Minute, 99*time.Minute),
		},
		{name: "the clamped turns leave nothing after the reserve: refused even though spec has 6 left",
			parent: clamped(run(3, 0, 0), 4, 100_000), wantErr: errRunBudgetExhausted},
		{name: "the clamped tokens leave nothing after the reserve: refused even though spec has 97000 left",
			parent: clamped(run(3, 3_000, 0), 10, 5_000), wantErr: errRunBudgetExhausted},
		{
			name: "no effective budget resolved yet: waits, never falls back to spec",
			parent: func() *v1.AgentSession {
				s := run(3, 30_000, 10*time.Minute)
				s.Status.EffectiveSettings = nil
				return s
			}(),
			wantErr: errRunBudgetUnresolved,
		},
		{
			name:   "a child still running, held in the run's outstanding allotments, holds its share",
			parent: withOutstanding(run(3, 30_000, 10*time.Minute), "req-a", 2, 10_000),
			want:   budget(2, 27_000, 45*time.Minute, 99*time.Minute),
		},
		{
			name:   "this request's own outstanding entry (a retried admission) is not counted against it",
			parent: withOutstanding(run(3, 30_000, 10*time.Minute), "req-self", 3, 31_500),
			want:   budget(3, 31_500, 45*time.Minute, 99*time.Minute),
		},
		{
			name:     "a live sibling the run does not list (admitted before the run kept its books): its allotment is held back",
			parent:   run(3, 30_000, 10*time.Minute),
			siblings: []v1.SubagentRequest{live("req-a", 2, 10_000)},
			want:     budget(2, 27_000, 45*time.Minute, 99*time.Minute),
		},
		{
			name:     "a sibling held in the run's outstanding allotments: counted once, from the run",
			parent:   withOutstanding(run(3, 30_000, 10*time.Minute), "req-a", 2, 10_000),
			siblings: []v1.SubagentRequest{live("req-a", 2, 10_000)},
			want:     budget(2, 27_000, 45*time.Minute, 99*time.Minute),
		},
		{
			name:     "a finished sibling not yet charged to the run: its own recorded usage is counted",
			parent:   run(3, 30_000, 10*time.Minute),
			siblings: []v1.SubagentRequest{finished("req-a", 2, 5_000, false)},
			want:     budget(2, 29_250, 45*time.Minute, 99*time.Minute),
		},
		{
			name:     "a finished sibling charged to the run: counted once, from the run's status.delegatedUsage",
			parent:   withCharge(run(3, 30_000, 10*time.Minute), "req-a", 2, 5_000),
			siblings: []v1.SubagentRequest{finished("req-a", 2, 5_000, true)},
			want:     budget(2, 29_250, 45*time.Minute, 99*time.Minute),
		},
		{
			name:   "a charged child whose request is gone: still counted from the run",
			parent: withCharge(run(3, 30_000, 10*time.Minute), "req-a", 2, 5_000),
			want:   budget(2, 29_250, 45*time.Minute, 99*time.Minute),
		},
		{
			name:   "a sibling that never ran (denied): holds nothing",
			parent: run(3, 30_000, 10*time.Minute),
			siblings: []v1.SubagentRequest{{ObjectMeta: metav1.ObjectMeta{Name: "req-a"},
				Status: v1.SubagentRequestStatus{Phase: v1.SubagentRequestPhaseDenied}}},
			want: budget(3, 31_500, 45*time.Minute, 99*time.Minute),
		},
		{
			name: "a limit the run does not set stays unset for the child, never read as spent",
			parent: func() *v1.AgentSession {
				s := run(3, 30_000, 10*time.Minute)
				s.Status.EffectiveSettings.Budget.SessionExpiration = metav1.Duration{}
				s.Status.EffectiveSettings.Budget.MaxTokens = 0
				return s
			}(),
			want: v1.BudgetConfig{MaxTurns: 3, MaxDuration: metav1.Duration{Duration: 45 * time.Minute}},
		},
		{
			name: "a two-turn run still admits a first child: one turn after the reserve rounds up to one",
			parent: func() *v1.AgentSession {
				s := run(0, 0, 0)
				s.Status.EffectiveSettings.Budget.MaxTurns = 2
				return s
			}(),
			want: budget(1, 45_000, 54*time.Minute, 108*time.Minute),
		},
		{name: "turns left equal to the reserve: refused", parent: run(9, 0, 0), wantErr: errRunBudgetExhausted},
		{name: "one turn more than the reserve: the child gets 1", parent: run(8, 0, 0),
			want: budget(1, 45_000, 54*time.Minute, 108*time.Minute)},
		{name: "tokens left equal to the reserve floor: refused", parent: run(1, 98_000, 0), wantErr: errRunBudgetExhausted},
		{name: "one token more than the reserve floor: the child gets 1", parent: run(1, 97_999, 0),
			want: budget(4, 1, 54*time.Minute, 108*time.Minute)},
		{name: "run time left equal to the reserve floor: refused", parent: withRunDuration(run(1, 0, 0), 59*time.Minute), wantErr: errRunBudgetExhausted},
		{name: "run time spent: refused", parent: run(1, 0, 61*time.Minute), wantErr: errRunBudgetExhausted},
		{name: "siblings hold the rest: refused", parent: run(3, 0, 0), siblings: []v1.SubagentRequest{live("req-a", 6, 1)}, wantErr: errRunBudgetExhausted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := childBudgetFromRun(tc.parent, "req-self", tc.siblings, now)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
