package hooks

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// A BrowserToolbox site declared unattended is granted to the session without a
// person being asked. That covers ACCESS TO THE SITE and nothing else. A class
// that requires an approved plan still requires one: the plan gate asks for the
// phase even when every site the phase names is already granted, because the
// gate reads the plan and its approvals and has no input that says where a
// slot's grant came from.
//
// This is deliberate, and this test exists so it is not "fixed": the only way a
// phase clears without a person is a derived approval (DeriveApproval), and
// nothing derives one from an unattended site.
func TestPlanGateEnforcing_StillAsksForAPhaseWhoseSitesAreAllUnattended(t *testing.T) {
	// The acting permission on a web host, as the browser toolbox declares it.
	desc := permDesc(t, "act", "web_host", "web_click", authz.External)
	plan := plangate.SessionPlan([]permsurface.Descriptor{desc})
	// The phase names only sites that an unattended declaration has granted.
	plan.Phases[0].Slots = []plangate.Slot{
		{Type: "web_host", ID: "app.example.com"},
		{Type: "web_host", ID: "billing.example.com"},
	}
	records := []plangateaudit.Content{plangate.PhaseAuthorityRecord(plan, 0, nil)}
	records[0].Event, records[0].PlanDigest, records[0].Mode = plangateaudit.EventPlanApproved, plan.Digest(), "enforcing"
	recorder := standingRecordFunc(func(_ context.Context, c plangateaudit.Content) error {
		records = append(records, c)
		return nil
	})

	// Wired as the runner wires an ordinary (non-goal) session: no derived
	// approval. An unattended site adds nothing to these dependencies.
	h := NewPlanGate(PlanGateDeps{
		Mode: "enforcing", RequirePlan: true,
		CurrentPlan: func() (plangate.Plan, bool) { return plan, true },
		Records:     func() []plangateaudit.Content { return records },
		Resolve:     surfaceResolver(t, []permsurface.Descriptor{desc}),
		Surface:     []permsurface.Descriptor{desc},
		Recorder:    recorder,
	})

	decision := evalTool(t, h, "web_click")

	// The gate's way of asking: the call may proceed only once the approval it
	// attaches here has been granted.
	require.NotNil(t, decision.Approval, "a person is asked to approve the phase")
	assert.Equal(t, pipeline.Allow, decision.Verdict, "an approval request is carried on an otherwise-allowing decision")
	for _, r := range records {
		assert.NotEqual(t, plangateaudit.EventPhaseApproved, r.Event, "nothing approved the phase on anyone's behalf")
	}
}
