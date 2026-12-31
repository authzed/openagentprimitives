package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

// A session parked on its time budget is not working, and says so with its own
// cause whether or not its prompt is still recorded as pending.
func TestDerivePauseAndWaitingCause_BudgetExtension(t *testing.T) {
	pending := []spiceboxv1alpha1.PendingInteraction{{RequestID: "bx1", Category: categories.BudgetExtension}}
	cases := []struct {
		name    string
		phase   string
		pending []spiceboxv1alpha1.PendingInteraction
	}{
		{name: "parked, prompt pending: paused on the budget", phase: spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, pending: pending},
		{name: "parked, no pending prompt: paused on the budget", phase: spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension},
		{name: "held during the park, prompt pending: paused on the budget", phase: spiceboxv1alpha1.AgentSessionPhaseHeld, pending: pending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &spiceboxv1alpha1.AgentSession{Status: spiceboxv1alpha1.AgentSessionStatus{
				Phase: tc.phase, PendingInteractions: tc.pending,
			}}
			paused, cause := derivePause(s)
			assert.True(t, paused)
			assert.Equal(t, channelevents.PauseCauseBudget, cause)
			assert.Equal(t, channelevents.PauseCauseBudget, waitingCause(s))
		})
	}
}
