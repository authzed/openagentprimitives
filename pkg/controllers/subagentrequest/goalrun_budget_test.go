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
	run := func(turns int32, in, out int64, startedAgo time.Duration) *v1.AgentSession {
		s := &v1.AgentSession{Spec: v1.AgentSessionSpec{Budget: &v1.BudgetConfig{
			MaxTurns: 10, MaxTokens: 10000,
			MaxDuration:       metav1.Duration{Duration: 180 * time.Second},
			SessionExpiration: metav1.Duration{Duration: 180 * time.Second},
		}}}
		started := metav1.NewTime(now.Add(-startedAgo))
		s.Status.StartedAt = &started
		s.Status.Progress = &v1.AgentSessionProgress{TurnCount: turns, InputTokens: in, OutputTokens: out}
		return s
	}
	live := func(turns int32, tokens int64) v1.SubagentRequest {
		return v1.SubagentRequest{Status: v1.SubagentRequestStatus{
			Phase:          v1.SubagentRequestPhaseRunning,
			AllottedBudget: &v1.BudgetConfig{MaxTurns: turns, MaxTokens: tokens},
		}}
	}
	cases := []struct {
		name     string
		parent   *v1.AgentSession
		siblings []v1.SubagentRequest
		want     v1.BudgetConfig
		wantErr  bool
	}{
		{
			name:   "no siblings: what the run has left",
			parent: run(3, 2000, 1000, 60*time.Second),
			want: v1.BudgetConfig{MaxTurns: 7, MaxTokens: 7000,
				MaxDuration:       metav1.Duration{Duration: 120 * time.Second},
				SessionExpiration: metav1.Duration{Duration: 120 * time.Second}},
		},
		{
			name:     "a live sibling's allotment is held back",
			parent:   run(3, 2000, 1000, 60*time.Second),
			siblings: []v1.SubagentRequest{live(4, 5000)},
			want: v1.BudgetConfig{MaxTurns: 3, MaxTokens: 2000,
				MaxDuration:       metav1.Duration{Duration: 120 * time.Second},
				SessionExpiration: metav1.Duration{Duration: 120 * time.Second}},
		},
		{
			name:   "a finished sibling holds nothing back (its usage is charged to the run)",
			parent: run(3, 2000, 1000, 60*time.Second),
			siblings: []v1.SubagentRequest{func() v1.SubagentRequest {
				s := live(4, 5000)
				s.Status.Phase = v1.SubagentRequestPhaseSucceeded
				return s
			}()},
			want: v1.BudgetConfig{MaxTurns: 7, MaxTokens: 7000,
				MaxDuration:       metav1.Duration{Duration: 120 * time.Second},
				SessionExpiration: metav1.Duration{Duration: 120 * time.Second}},
		},
		{
			name: "a limit the run does not set stays unset for the child, never read as spent",
			parent: func() *v1.AgentSession {
				s := run(3, 2000, 1000, 60*time.Second)
				s.Spec.Budget.SessionExpiration = metav1.Duration{}
				s.Spec.Budget.MaxTokens = 0
				return s
			}(),
			want: v1.BudgetConfig{MaxTurns: 7,
				MaxDuration: metav1.Duration{Duration: 120 * time.Second}},
		},
		{name: "turns spent: exhausted", parent: run(10, 0, 0, 0), wantErr: true},
		{name: "tokens spent: exhausted", parent: run(1, 6000, 4000, 0), wantErr: true},
		{name: "run time spent: exhausted", parent: run(1, 0, 0, 181*time.Second), wantErr: true},
		{name: "siblings hold the rest: exhausted", parent: run(3, 2000, 1000, 0), siblings: []v1.SubagentRequest{live(7, 1)}, wantErr: true},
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
