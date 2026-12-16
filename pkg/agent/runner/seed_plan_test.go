package runner_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
)

// The seed plan (a session that declares none) covers what the dispatcher
// checks, and nothing the plan gate governs on its own: handing work to another
// agent must stay a planned or approved step, never a default.
func TestSeedPlan_LeavesPlanGateGovernedToolsOut(t *testing.T) {
	tools := append(meta.Load(), quickTool{}, meta.NewDelegateTool(meta.DelegateConfig{}))
	seed := runner.SeedPlan(tools)
	require.Len(t, seed.Phases, 1)
	var handles []string
	for _, h := range seed.Phases[0].Permissions {
		handles = append(handles, h.String())
	}
	assert.NotContains(t, handles, "tool:delegate", "delegation is not part of the default plan")

	_, planned := tool.PlanGateHandle(meta.NewDelegateTool(meta.DelegateConfig{}))
	assert.True(t, planned, "control: delegate is still something a plan can name")
}
