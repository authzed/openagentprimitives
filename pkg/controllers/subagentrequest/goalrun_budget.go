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

// The reserve a goal run keeps back for itself when it delegates. A child that
// spends everything it was given must still leave the run room to take the
// child's answer and report its result; without a reserve the run's own budget
// check trips straight after the delegate call returns, and the delegated work
// is lost.
//
//   - Turns: one, the turn the run reports from.
//   - Tokens: a tenth of what is left, at least runReserveMinTokens. A run's
//     budget check happens before each model call, so the run needs only to be
//     under its limit to make that call; the margin covers the child's own
//     last call, which can overshoot the child's limit before its check trips.
//   - Run time (maxDuration and sessionExpiration): a tenth of what is left, at
//     least runReserveMinDuration. The floor also covers status.runDuration
//     being up to one flush interval (30s) behind the run's live clock.
//
// The remainder after the reserve is what the child gets; if nothing is left
// the delegation is refused.
const (
	runReserveTurns       int32 = 1
	runReserveDivisor           = 10
	runReserveMinTokens   int64 = 2000
	runReserveMinDuration       = time.Minute
)

func reserveTokens(left int64) int64 {
	return max(left/runReserveDivisor, runReserveMinTokens)
}

func reserveDuration(left time.Duration) time.Duration {
	return max(left/runReserveDivisor, runReserveMinDuration)
}

// childBudgetFromRun is the budget a goal run's child starts with: what the
// run has left of the limits its managers approved, less the run's reserve
// (above), so the child's spending stays inside them and the run can still
// report.
//
// What the run has used is counted from three sources, none twice:
//
//   - the run's own usage, status.progress (turns and tokens), and its active
//     run time, status.runDuration (wall clock since it started when the runner
//     has not written one yet, which only over-counts);
//   - its finished children already charged to it, status.delegatedUsage;
//   - every other sibling request not in status.delegatedUsage: its recorded
//     usage (status.childUsage) once it has finished, or its allotment while it
//     is still running. A sibling the controller has charged has
//     status.chargedToParent set and an entry in the run's
//     status.delegatedUsage; the entry is what decides, so a sibling counted
//     there is never counted again from its own request.
//
// parent must be read past the cache, after siblings were listed: a charge
// lands on the run before the request's marker, so a sibling seen uncharged in
// the list is at worst counted twice (the safe direction), never missed.
//
// sessionExpiration is wall clock since the run started, as the runner
// enforces it.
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
	charged := parent.Status.DelegatedTotal()
	usedTurns += charged.TurnCount
	usedTokens += charged.InputTokens + charged.OutputTokens
	for i := range siblings {
		s := &siblings[i]
		if parent.Status.HasDelegatedCharge(s.Name) {
			continue
		}
		switch {
		case s.Status.ChildUsage != nil:
			usedTurns += s.Status.ChildUsage.TurnCount
			usedTokens += s.Status.ChildUsage.InputTokens + s.Status.ChildUsage.OutputTokens
		case !s.IsTerminal() && s.Status.AllottedBudget != nil:
			usedTurns += s.Status.AllottedBudget.MaxTurns
			usedTokens += s.Status.AllottedBudget.MaxTokens
		}
	}
	started := parent.CreationTimestamp.Time
	if parent.Status.StartedAt != nil {
		started = parent.Status.StartedAt.Time
	}
	wall := now.Sub(started)
	active := wall
	if rd := parent.Status.RunDuration; rd != nil {
		active = rd.Duration
	}

	// A zero limit is "no limit" (BudgetConfig's own convention) and passes to
	// the child unset; only a limit the run actually has can run out.
	var out v1.BudgetConfig
	exhausted := false
	if b.MaxTurns > 0 {
		out.MaxTurns = b.MaxTurns - usedTurns - runReserveTurns
		exhausted = exhausted || out.MaxTurns <= 0
	}
	if b.MaxTokens > 0 {
		left := b.MaxTokens - usedTokens
		out.MaxTokens = left - reserveTokens(left)
		exhausted = exhausted || out.MaxTokens <= 0
	}
	if b.MaxDuration.Duration > 0 {
		left := b.MaxDuration.Duration - active
		out.MaxDuration = metav1.Duration{Duration: left - reserveDuration(left)}
		exhausted = exhausted || out.MaxDuration.Duration <= 0
	}
	if b.SessionExpiration.Duration > 0 {
		left := b.SessionExpiration.Duration - wall
		out.SessionExpiration = metav1.Duration{Duration: left - reserveDuration(left)}
		exhausted = exhausted || out.SessionExpiration.Duration <= 0
	}
	if exhausted {
		return v1.BudgetConfig{}, fmt.Errorf("%w: after the reserve the run keeps to finish its own work, %d turns, %d tokens and %s of run time are left for a child",
			errRunBudgetExhausted, max(out.MaxTurns, 0), max(out.MaxTokens, 0), max(out.MaxDuration.Duration, 0).Round(time.Second))
	}
	return out, nil
}
