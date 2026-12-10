package subagentrequest

import (
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// errRunBudgetExhausted reports a goal run with nothing left to give a child.
var errRunBudgetExhausted = errors.New("the goal run has used its approved limits")

// childBudgetFromRun is the budget a goal run's child starts with: what the
// run has left of the limits its managers approved, so the child's spending
// stays inside them. Left means the run's spec.budget less what the run itself
// has used (status.progress, and the run time since it started) less what
// its other children still running were allotted. A finished child holds
// nothing back: its usage has been charged to the run's own counters.
//
// Any figure at or below zero refuses the delegation: a child started with
// nothing would fail on its first turn, and a run that has spent its limits
// should not be starting new work.
func childBudgetFromRun(parent *v1.AgentSession, siblings []v1.SubagentRequest, now time.Time) (v1.BudgetConfig, error) {
	b := parent.Spec.Budget
	if b == nil {
		return v1.BudgetConfig{}, fmt.Errorf("%w: the run carries no approved limits", errRunBudgetExhausted)
	}
	var usedTurns int32
	var usedTokens int64
	if p := parent.Status.Progress; p != nil {
		usedTurns = p.TurnCount
		usedTokens = p.InputTokens + p.OutputTokens
	}
	for i := range siblings {
		s := &siblings[i]
		if s.IsTerminal() || s.Status.AllottedBudget == nil {
			continue
		}
		usedTurns += s.Status.AllottedBudget.MaxTurns
		usedTokens += s.Status.AllottedBudget.MaxTokens
	}
	started := parent.CreationTimestamp.Time
	if parent.Status.StartedAt != nil {
		started = parent.Status.StartedAt.Time
	}
	elapsed := now.Sub(started)

	// A zero limit is "no limit" (BudgetConfig's own convention) and passes to
	// the child unset; only a limit the run actually has can run out.
	var out v1.BudgetConfig
	exhausted := false
	if b.MaxTurns > 0 {
		out.MaxTurns = b.MaxTurns - usedTurns
		exhausted = exhausted || out.MaxTurns <= 0
	}
	if b.MaxTokens > 0 {
		out.MaxTokens = b.MaxTokens - usedTokens
		exhausted = exhausted || out.MaxTokens <= 0
	}
	if b.MaxDuration.Duration > 0 {
		out.MaxDuration = metav1.Duration{Duration: b.MaxDuration.Duration - elapsed}
		exhausted = exhausted || out.MaxDuration.Duration <= 0
	}
	if b.SessionExpiration.Duration > 0 {
		out.SessionExpiration = metav1.Duration{Duration: b.SessionExpiration.Duration - elapsed}
		exhausted = exhausted || out.SessionExpiration.Duration <= 0
	}
	if exhausted {
		return v1.BudgetConfig{}, fmt.Errorf("%w: %d turns, %d tokens and %s left",
			errRunBudgetExhausted, max(out.MaxTurns, 0), max(out.MaxTokens, 0), max(out.MaxDuration.Duration, 0).Round(time.Second))
	}
	return out, nil
}
