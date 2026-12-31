package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTransition_BudgetExtension(t *testing.T) {
	parked := State{Phase: PhaseAwaitingBudgetExtension, Region: RegionOperatorPost}
	running := State{Phase: PhaseRunning, Region: RegionRunner}
	failed := State{Phase: PhaseFailed, Region: RegionOperatorPost, FailureReason: "RunnerCrash"}
	logOnly := func(e Event) []Effect { return []Effect{AppendLog{Event: e}} }
	failedOverBudget := State{Phase: PhaseFailed, Region: RegionOperatorPost, FailureReason: "BudgetExceeded"}
	failEffects := func(e Event) []Effect {
		return []Effect{AppendLog{Event: e}, ProjectStatus{}, MarkPlanStopped{}}
	}

	parkedAt := func(ask int32) State {
		s := parked
		s.BudgetExtensionAsk = ask
		return s
	}

	cases := []struct {
		name    string
		start   State
		event   Event
		want    State
		effects func(Event) []Effect
	}{
		{name: "Running: BudgetExtensionAsked parks in operator-post", start: running, event: BudgetExtensionAsked{}, want: parked, effects: project},
		{name: "Pending: BudgetExtensionAsked parks a wake that starts over budget", start: State{Phase: PhasePending, Region: RegionOperatorPre}, event: BudgetExtensionAsked{}, want: parked, effects: project},
		{name: "Idle: BudgetExtensionAsked parks", start: State{Phase: PhaseIdle, Region: RegionRunner}, event: BudgetExtensionAsked{}, want: parked, effects: project},
		{name: "Failed is sticky: BudgetExtensionAsked only logs", start: failed, event: BudgetExtensionAsked{}, want: failed, effects: logOnly},

		{
			name:  "parked and slept: BudgetExtensionGranted returns to Pending, awake",
			start: State{Phase: PhaseAwaitingBudgetExtension, Region: RegionOperatorPost, Slept: true},
			event: BudgetExtensionGranted{}, want: State{Phase: PhasePending, Region: RegionOperatorPre}, effects: project,
		},
		{
			name:  "parked: Sleep keeps the phase and marks it slept",
			start: parkedAt(1), event: Sleep{},
			want:    State{Phase: PhaseAwaitingBudgetExtension, Region: RegionOperatorPost, BudgetExtensionAsk: 1, Slept: true},
			effects: project,
		},
		{name: "Running: BudgetExtensionGranted only logs", start: running, event: BudgetExtensionGranted{}, want: running, effects: logOnly},
		{name: "Failed is sticky: BudgetExtensionGranted stays Failed", start: failed, event: BudgetExtensionGranted{}, want: failed, effects: logOnly},

		{name: "parked: BudgetExtensionDeclined fails BudgetExceeded and stops the plan", start: parked, event: BudgetExtensionDeclined{}, want: failedOverBudget, effects: failEffects},
		{name: "Running: BudgetExtensionDeclined only logs", start: running, event: BudgetExtensionDeclined{}, want: running, effects: logOnly},
		{name: "parked: BudgetExtensionTimedOut fails BudgetExceeded and stops the plan", start: parked, event: BudgetExtensionTimedOut{}, want: failedOverBudget, effects: failEffects},
		{name: "Running: BudgetExtensionTimedOut only logs", start: running, event: BudgetExtensionTimedOut{}, want: running, effects: logOnly},

		{name: "parked: WakeRequested only logs, so only a grant un-parks", start: parked, event: WakeRequested{}, want: parked, effects: logOnly},

		{
			name:  "awaiting user input: BudgetExtensionAsked parks and clears the flag",
			start: State{Phase: PhaseRunning, Region: RegionRunner, AwaitingUserInput: true},
			event: BudgetExtensionAsked{Ask: 1}, want: parkedAt(1), effects: project,
		},
		{name: "higher ask: BudgetExtensionAsked records it", start: parkedAt(1), event: BudgetExtensionAsked{Ask: 2}, want: parkedAt(2), effects: project},
		{name: "lower ask: BudgetExtensionAsked does not lower the recorded one", start: parkedAt(2), event: BudgetExtensionAsked{Ask: 1}, want: parkedAt(2), effects: project},
		{name: "stale grant: BudgetExtensionGranted stays parked", start: parkedAt(2), event: BudgetExtensionGranted{Ask: 1}, want: parkedAt(2), effects: logOnly},
		{name: "stale refusal: BudgetExtensionDeclined stays parked", start: parkedAt(2), event: BudgetExtensionDeclined{Ask: 1}, want: parkedAt(2), effects: logOnly},
		{name: "stale timeout: BudgetExtensionTimedOut stays parked", start: parkedAt(2), event: BudgetExtensionTimedOut{Ask: 1}, want: parkedAt(2), effects: logOnly},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, effects := Transition(tc.start, tc.event)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.effects(tc.event), effects)
		})
	}
}

// The fold orders by region within a turn, so two asks of one turn both land
// before either answer. The ask number is what pairs an answer with its ask.
func TestFold_BudgetExtensionRepeatedAsks(t *testing.T) {
	asked := func(n int32) Event { return BudgetExtensionAsked{Ask: n} }
	granted := func(n int32) Event { return BudgetExtensionGranted{Ask: n} }

	cases := []struct {
		name       string
		events     []Event
		wantPhase  Phase
		wantReason string
	}{
		{name: "both asks before both answers, second declined: Failed", events: []Event{asked(1), asked(2), granted(1), BudgetExtensionDeclined{Ask: 2}}, wantPhase: PhaseFailed, wantReason: "BudgetExceeded"},
		{name: "both asks before both grants: Pending", events: []Event{asked(1), asked(2), granted(1), granted(2)}, wantPhase: PhasePending},
		{name: "second ask unanswered: still parked", events: []Event{asked(1), asked(2), granted(1)}, wantPhase: PhaseAwaitingBudgetExtension},
		{name: "answers in order, second timed out: Failed", events: []Event{asked(1), granted(1), asked(2), BudgetExtensionTimedOut{Ask: 2}}, wantPhase: PhaseFailed, wantReason: "BudgetExceeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Fold(tc.events)
			assert.Equal(t, tc.wantPhase, got.Phase)
			assert.Equal(t, tc.wantReason, got.FailureReason)
		})
	}
}
