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
	cases := []struct {
		name     string
		parent   *v1.AgentSession
		siblings []v1.SubagentRequest
		want     v1.BudgetConfig
		wantErr  bool
	}{
		{
			// 7 turns left less 1; 70k tokens less 10%; 50m and 110m less 10%.
			name:   "no siblings: what the run has left, less the run's reserve",
			parent: run(3, 30_000, 10*time.Minute),
			want:   budget(6, 63_000, 45*time.Minute, 99*time.Minute),
		},
		{
			name:   "maxDuration counts the run's active run time; sessionExpiration the wall clock",
			parent: withRunDuration(run(3, 30_000, 100*time.Minute), 5*time.Minute),
			want:   budget(6, 63_000, 49*time.Minute+30*time.Second, 18*time.Minute),
		},
		{
			name:   "a small remainder keeps the floors back: 2000 tokens and a minute",
			parent: withRunDuration(run(3, 90_000, 110*time.Minute), 55*time.Minute),
			want:   budget(6, 8_000, 4*time.Minute, 9*time.Minute),
		},
		{
			name:     "a live sibling's allotment is held back",
			parent:   run(3, 30_000, 10*time.Minute),
			siblings: []v1.SubagentRequest{live("req-a", 2, 10_000)},
			want:     budget(4, 54_000, 45*time.Minute, 99*time.Minute),
		},
		{
			name:     "a finished sibling not yet charged to the run: its own recorded usage is counted",
			parent:   run(3, 30_000, 10*time.Minute),
			siblings: []v1.SubagentRequest{finished("req-a", 2, 5_000, false)},
			want:     budget(4, 58_500, 45*time.Minute, 99*time.Minute),
		},
		{
			name:     "a finished sibling charged to the run: counted once, from the run's status.delegatedUsage",
			parent:   withCharge(run(3, 30_000, 10*time.Minute), "req-a", 2, 5_000),
			siblings: []v1.SubagentRequest{finished("req-a", 2, 5_000, true)},
			want:     budget(4, 58_500, 45*time.Minute, 99*time.Minute),
		},
		{
			name:   "a charged child whose request is gone: still counted from the run",
			parent: withCharge(run(3, 30_000, 10*time.Minute), "req-a", 2, 5_000),
			want:   budget(4, 58_500, 45*time.Minute, 99*time.Minute),
		},
		{
			name:   "a sibling that never ran (denied): holds nothing",
			parent: run(3, 30_000, 10*time.Minute),
			siblings: []v1.SubagentRequest{{ObjectMeta: metav1.ObjectMeta{Name: "req-a"},
				Status: v1.SubagentRequestStatus{Phase: v1.SubagentRequestPhaseDenied}}},
			want: budget(6, 63_000, 45*time.Minute, 99*time.Minute),
		},
		{
			name: "a limit the run does not set stays unset for the child, never read as spent",
			parent: func() *v1.AgentSession {
				s := run(3, 30_000, 10*time.Minute)
				s.Spec.Budget.SessionExpiration = metav1.Duration{}
				s.Spec.Budget.MaxTokens = 0
				return s
			}(),
			want: v1.BudgetConfig{MaxTurns: 6, MaxDuration: metav1.Duration{Duration: 45 * time.Minute}},
		},
		{name: "turns left equal to the reserve: refused", parent: run(9, 0, 0), wantErr: true},
		{name: "one turn more than the reserve: the child gets 1", parent: run(8, 0, 0),
			want: budget(1, 90_000, 54*time.Minute, 108*time.Minute)},
		{name: "tokens left equal to the reserve floor: refused", parent: run(1, 98_000, 0), wantErr: true},
		{name: "one token more than the reserve floor: the child gets 1", parent: run(1, 97_999, 0),
			want: budget(8, 1, 54*time.Minute, 108*time.Minute)},
		{name: "run time left equal to the reserve floor: refused", parent: withRunDuration(run(1, 0, 0), 59*time.Minute), wantErr: true},
		{name: "run time spent: refused", parent: run(1, 0, 61*time.Minute), wantErr: true},
		{name: "siblings hold the rest: refused", parent: run(3, 0, 0), siblings: []v1.SubagentRequest{live("req-a", 6, 1)}, wantErr: true},
		{name: "no approved limits: refused", parent: &v1.AgentSession{}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := childBudgetFromRun(tc.parent, tc.siblings, now)
			if tc.wantErr {
				require.ErrorIs(t, err, errRunBudgetExhausted)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
