package runner

import (
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
)

// SeedPlan is the plan a session runs under until it declares one: a single
// phase covering every permission the dispatcher checks (plangate.SessionPlan).
// Built from tool.DispatchCandidates, not the plannable surface, so the tools
// the plan gate governs on its own (delegate and its siblings) are not in it.
// Both wiring sites (the runner binary and the e2e harness) call this, so the
// seed cannot differ between them.
func SeedPlan(tools []tool.Tool) plangate.Plan {
	return plangate.SessionPlan(permsurface.Enumerate(tool.DispatchCandidates(tools)))
}
