package tool

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
)

// governedTool is stateless at dispatch but opts into plan-gate governance,
// the shape of delegate.
type governedTool struct{ fakeTool }

func (governedTool) PlanGateGoverned() bool { return true }

func TestCandidates_PlanGateGovernedToolIsPlannable(t *testing.T) {
	surface := permsurface.Enumerate(Candidates([]Tool{
		governedTool{fakeTool{name: "delegate", perm: authz.Permission{StateImpact: authz.Stateless}}},
		fakeTool{name: "update_plan", perm: authz.Permission{StateImpact: authz.Stateless}},
	}))

	require.Len(t, surface, 1, "only the governed tool is on the surface; an ordinary stateless tool still is not")
	assert.Equal(t, "tool:delegate", surface[0].Handle.String(),
		"a plan can declare the spawn the gate governs, instead of needing an amendment at call time")
	assert.Equal(t, authz.Readwrite, surface[0].StateImpact,
		"a phase that delegates spawns work, so it never clears on its own as read-only")
}
