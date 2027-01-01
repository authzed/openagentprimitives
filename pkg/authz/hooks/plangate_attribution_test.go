package hooks

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz/plangate"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

func TestPlanGateAttribution(t *testing.T) {
	prior := widerPlan(t)
	_, plan := approvalGate(t, &fakeRecorder{}, nil)
	grant := func(p plangate.Plan) plangateaudit.Content {
		r := plangate.PhaseAuthorityRecord(p, 0, nil)
		r.Event, r.PlanDigest, r.Provenance = plangateaudit.EventPhaseApproved, p.Digest(), "plan_gate:approved"
		return r
	}
	denial := grant(plan)
	denial.Event = plangateaudit.EventDenied
	cleared := grant(plan)
	cleared.Event = plangateaudit.EventApprovalsCleared
	for _, tc := range []struct {
		name, tool, coverage, event string
		records                     []plangateaudit.Content
		ask, deny                   bool
	}{
		{"frozen only", "read_issue", "not_covered", plangateaudit.EventCardBuilt, nil, true, false},
		{"direct", "read_issue", "direct", plangateaudit.EventGateAllowed, []plangateaudit.Content{grant(plan)}, false, false},
		{"carried", "read_issue", "carried", plangateaudit.EventGateAllowed, []plangateaudit.Content{grant(prior)}, false, false},
		{"denied", "read_issue", "denied", plangateaudit.EventCardBuilt, []plangateaudit.Content{grant(prior), denial}, false, true},
		{"cleared", "read_issue", "not_covered", plangateaudit.EventCardBuilt, []plangateaudit.Content{grant(plan), cleared}, true, false},
		{"outside ceiling", "update_issue", "direct", plangateaudit.EventGateWouldDeny, []plangateaudit.Content{grant(plan)}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := append(planApprovedRecs(prior), planApprovedRecs(plan)...)
			history = append(history, tc.records...)
			recorder := &fakeRecorder{}
			gate, _ := approvalGate(t, recorder, history)
			gate.deps.Now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
			decision := evalTool(t, gate, tc.tool)
			require.Equal(t, tc.ask, decision.Approval != nil)
			require.Equal(t, tc.deny, decision.Verdict == pipeline.Deny)
			require.Len(t, recorder.recs, 1)
			call := recorder.last(t)
			got, err := plangate.Explain(context.Background(), append(history, call), call.UseID)
			require.NoError(t, err)
			require.Equal(t, tc.event, got.GateEvent)
			require.Equal(t, call.Outcome, got.GateOutcome)
			require.Equal(t, tc.coverage, got.PhaseCoverage)
			if tc.coverage == "carried" || tc.coverage == "direct" {
				require.Equal(t, "not_covered", got.Analysis.Without[0].Coverage)
			}
		})
	}
}
