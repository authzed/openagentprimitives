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

// errRunBudgetUnresolved reports a goal run whose effective budget the
// AgentSession controller has not stamped yet. The run's runner is held to
// that budget, not to spec.budget, so a share cut from spec.budget could
// exceed what the run may spend; the request waits instead.
var errRunBudgetUnresolved = errors.New("the goal run's effective budget is not resolved yet")

// How a goal run's remaining limits are shared with a child it delegates to.
//
// The reserve: what the run keeps back for itself. A child that spends
// everything it was given must still leave the run room to take the child's
// answer and report its result; without a reserve the run's own budget check
// trips straight after the delegate call returns, and the delegated work is
// lost.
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
// The split: a child gets at most half of the turns and tokens left after the
// reserve (childShareDivisor), rounded UP, so a run can start a second child
// (a quarter), a third (an eighth), and so on while earlier ones are still
// running, and a small budget still admits a first child: one turn left after
// the reserve gives that child one turn. Run time is not split: a child's run
// time passes alongside its siblings' and the run's own rather than adding to
// them, so each child may run for whatever time is left after the reserve.
//
// If nothing is left after the reserve, the delegation is refused.
const (
	runReserveTurns       int32 = 1
	runReserveDivisor           = 10
	runReserveMinTokens   int64 = 2000
	runReserveMinDuration       = time.Minute
	childShareDivisor           = 2
)

func reserveTokens(left int64) int64 {
	return max(left/runReserveDivisor, runReserveMinTokens)
}

func reserveDuration(left time.Duration) time.Duration {
	return max(left/runReserveDivisor, runReserveMinDuration)
}

// childShare is a child's part of what is left after the reserve: half,
// rounded up, so any positive remainder admits a child. Zero or less stays as
// it is, for the caller to refuse.
func childShare[T int32 | int64](avail T) T {
	if avail <= 0 {
		return avail
	}
	return (avail + childShareDivisor - 1) / childShareDivisor
}

// childBudgetFromRun is the budget a goal run's child (the one request names)
// starts with: a share (above) of what the run has left of its EFFECTIVE
// budget after the run's reserve. The effective budget
// (status.effectiveSettings.budget) is the one the run's runner enforces: the
// approved spec.budget clamped to the class, root, namespace and cluster
// ceilings. Unresolved, the delegation waits (errRunBudgetUnresolved).
//
// What the run has used is counted from these sources, none twice:
//
//   - the run's own usage, status.progress (turns and tokens), and its active
//     run time, status.runDuration (wall clock since it started when the runner
//     has not written one yet, which only over-counts);
//   - its finished children, charged in status.delegatedUsage;
//   - its children still running, held in status.outstandingAllotments
//     (except request's own entry: a retry of this admission);
//   - any other sibling request in neither list (one admitted before the run
//     kept these lists): its status.childUsage once it has finished, or its
//     allotment while it is running.
//
// parent must be read past the cache, after siblings were listed.
//
// sessionExpiration is wall clock since the run started, as the runner
// enforces it.
func childBudgetFromRun(parent *v1.AgentSession, request string, siblings []v1.SubagentRequest, now time.Time) (v1.BudgetConfig, error) {
	if parent.Status.EffectiveSettings == nil {
		return v1.BudgetConfig{}, errRunBudgetUnresolved
	}
	b := parent.Status.EffectiveSettings.Budget
	var usedTurns int32
	var usedTokens int64
	if p := parent.Status.Progress; p != nil {
		usedTurns = p.TurnCount
		usedTokens = p.InputTokens + p.OutputTokens
	}
	charged := parent.Status.DelegatedTotal()
	usedTurns += charged.TurnCount
	usedTokens += charged.InputTokens + charged.OutputTokens
	for _, a := range parent.Status.OutstandingAllotments {
		if a.Request == request {
			continue
		}
		usedTurns += a.Budget.MaxTurns
		usedTokens += a.Budget.MaxTokens
	}
	for i := range siblings {
		s := &siblings[i]
		if s.Name == request || parent.Status.HasDelegatedCharge(s.Name) || parent.Status.OutstandingFor(s.Name) != nil {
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
		out.MaxTurns = childShare(b.MaxTurns - usedTurns - runReserveTurns)
		exhausted = exhausted || out.MaxTurns <= 0
	}
	if b.MaxTokens > 0 {
		left := b.MaxTokens - usedTokens
		out.MaxTokens = childShare(left - reserveTokens(left))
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
