package plangate

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

func explainRecord(plan Plan, event string) plangateaudit.Content {
	r := PhaseAuthorityRecord(plan, 0, nil)
	r.PlanDigest = plan.Digest()
	r.Event = event
	return r
}

func TestExplainNarrowedPlan(t *testing.T) {
	read := handle(t, "list", "widget")
	write := handle(t, "update", "widget")
	prior := Plan{Phases: []Phase{{Permissions: []permsurface.Handle{read, write}, Max: MaxSpec{Count: 1}}}}
	current := Plan{Phases: []Phase{{Permissions: []permsurface.Handle{read}, Max: MaxSpec{Count: 1}}}}
	grant := explainRecord(prior, plangateaudit.EventPhaseApproved)
	grant.Provenance = "plan_gate:approved"
	call := explainRecord(current, plangateaudit.EventGateAllowed)
	call.UseID, call.Mode, call.Handle, call.Outcome = "call-7", "enforcing", read.String(), plangateaudit.OutcomeAllow
	history := []plangateaudit.Content{
		explainRecord(prior, plangateaudit.EventPlanApproved), grant,
		explainRecord(current, plangateaudit.EventPlanApproved), call,
	}
	before, err := json.Marshal(history)
	require.NoError(t, err)
	report, err := Explain(context.Background(), history, call.UseID)
	require.NoError(t, err)
	require.Equal(t, current.Digest(), report.PlanDigest)
	require.Equal(t, "carried", report.PhaseCoverage)
	require.Len(t, report.Grants, 1)
	require.Equal(t, prior.Digest(), report.Grants[0].PlanDigest)
	require.Equal(t, "human_phase", report.Grants[0].Source)
	require.True(t, report.Analysis.Complete)
	require.Equal(t, [][]string{{"g1"}}, report.Analysis.MinimalSets)
	require.Equal(t, "not_covered", report.Analysis.Without[0].Coverage)

	for _, later := range []plangateaudit.Content{
		explainRecord(prior, plangateaudit.EventPlanApproved),
		explainRecord(current, plangateaudit.EventPhaseApproved),
		explainRecord(current, plangateaudit.EventDenied),
		explainRecord(current, plangateaudit.EventApprovalsCleared),
	} {
		after, err := Explain(context.Background(), append(history, later), call.UseID)
		require.NoError(t, err)
		require.Equal(t, report, after)
	}
	after, err := json.Marshal(history)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestExplainUncertainAndFixedAuthority(t *testing.T) {
	history, id := explainAlternativeHistory(t, 1)
	prior, grant, current, call := history[0], history[1], history[2], history[3]
	standing := grant
	standing.Provenance = "standing_authorization"
	standing.ApprovalAuthority = &plangateaudit.ApprovalAuthority{
		Kind: plangateaudit.AuthorityGoalPrivateDelivery, Reference: "ref", DecisionRef: "decision",
		OccurrenceID: "occurrence", SessionUID: "session",
	}
	clear := plangateaudit.Content{Event: plangateaudit.EventApprovalsCleared, PlanDigest: prior.PlanDigest}
	corrupt := grant
	corrupt.Ceiling = []string{"invalid handle"}
	unknown := grant
	unknown.Provenance = "unrecognized"
	badKey := grant
	badKey.PhaseKey = current.PhaseKey
	badPrior := prior
	badPrior.MaxCount++
	secondGrant := grant
	secondGrant.MaxCount--
	for _, tc := range []struct {
		name, coverage, limitation string
		history                    []plangateaudit.Content
	}{
		{"standing", "carried", "", []plangateaudit.Content{prior, standing, current, call}},
		{"cleared before replan", "unresolved", "coverage_depends_on_records_preceding_a_clear", []plangateaudit.Content{prior, grant, clear, current, call}},
		{"corrupt ceiling", "unresolved", "historical_grant_authority_unverified", []plangateaudit.Content{prior, corrupt, current, call}},
		{"missing predecessor", "unresolved", "historical_grant_authority_unverified", []plangateaudit.Content{grant, current, call}},
		{"inconsistent prior digest", "unresolved", "historical_grant_authority_unverified", []plangateaudit.Content{badPrior, grant, current, call}},
		{"wrong phase key", "unresolved", "historical_grant_authority_unverified", []plangateaudit.Content{prior, badKey, current, call}},
		{"superseding grant", "carried", "superseding_grants_with_different_authority", []plangateaudit.Content{prior, grant, secondGrant, current, call}},
		{"missing current plan", "unknown", "historical_plan_or_phase_unverified", []plangateaudit.Content{prior, grant, call}},
		{"unknown provenance", "carried", "grant_provenance_unknown", []plangateaudit.Content{prior, unknown, current, call}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, err := Explain(context.Background(), tc.history, id)
			require.NoError(t, err)
			require.Equal(t, tc.coverage, report.PhaseCoverage)
			if tc.limitation != "" {
				require.Contains(t, report.Limitations, tc.limitation)
			}
			if tc.name == "standing" {
				require.True(t, report.Grants[0].Fixed)
				require.True(t, report.Analysis.Complete)
				require.Equal(t, [][]string{{}}, report.Analysis.MinimalSets)
			}
		})
	}
}

func TestExplainRecordedPartialGrantDoesNotCoverAddedSlot(t *testing.T) {
	read := handle(t, "list", "widget")
	slot := Slot{Type: "widget", ID: "example"}
	prior := Plan{Phases: []Phase{{
		Permissions: []permsurface.Handle{read}, Max: MaxSpec{Count: 2}, Slots: []Slot{slot},
	}}}
	grant := explainRecord(prior, plangateaudit.EventPhaseApproved)
	// The host narrows SlotRefs/Slots after checking delegation and retains
	// the key of the phase that appeared on the approval card.
	grant.SlotRefs, grant.Slots, grant.Provenance = nil, nil, "plan_gate:approved"
	current := Plan{Phases: []Phase{{
		Permissions: []permsurface.Handle{read}, Max: MaxSpec{Count: 1}, Slots: []Slot{slot},
	}}}
	call := explainRecord(current, plangateaudit.EventCardBuilt)
	call.UseID, call.Mode, call.Handle, call.Outcome = "read-1", "enforcing", read.String(), plangateaudit.OutcomeDenied
	report, err := Explain(context.Background(), []plangateaudit.Content{
		explainRecord(prior, plangateaudit.EventPlanApproved), grant,
		explainRecord(current, plangateaudit.EventPlanApproved), call,
	}, call.UseID)
	require.NoError(t, err)
	require.Equal(t, "not_covered", report.PhaseCoverage)
	require.Empty(t, report.Analysis.MinimalSets)
	require.False(t, report.Analysis.Complete)
}

func TestExplainTrialDoesNotTurnAmendmentIntoPhaseGrant(t *testing.T) {
	history, id := explainAlternativeHistory(t, 1)
	prior, amendment, current, call := history[0], history[1], history[2], history[3]
	amendment.Handle = call.Handle
	grant := current
	grant.Event, grant.Provenance = plangateaudit.EventPhaseApproved, "plan_gate:approved"
	report, err := Explain(context.Background(), []plangateaudit.Content{prior, amendment, current, grant, call}, id)
	require.NoError(t, err)
	require.Equal(t, "direct", report.PhaseCoverage)
	require.False(t, report.Analysis.Complete)
	require.Empty(t, report.Analysis.MinimalSets)
	require.Equal(t, "unresolved", report.Analysis.Without[0].Coverage)
}

func TestExplainPreCallState(t *testing.T) {
	read := handle(t, "list", "widget")
	plan := Plan{Phases: []Phase{{
		Permissions: []permsurface.Handle{read}, Max: MaxSpec{Count: 1}, Budget: BudgetSpec{Calls: 1},
	}}}
	frozen := explainRecord(plan, plangateaudit.EventPlanApproved)
	grant := explainRecord(plan, plangateaudit.EventPhaseApproved)
	grant.Provenance = "plan_gate:tier0"
	call := explainRecord(plan, plangateaudit.EventGateAllowed)
	call.UseID, call.Mode, call.Handle, call.Outcome = "first", "enforcing", read.String(), plangateaudit.OutcomeAllow
	next := call
	next.UseID, next.Event, next.Outcome = "next", plangateaudit.EventGateWouldDeny, plangateaudit.OutcomeDenied
	history := []plangateaudit.Content{frozen, grant, call, next}
	ctx := context.Background()
	first, err := Explain(ctx, history, call.UseID)
	require.NoError(t, err)
	require.Equal(t, new(false), first.BudgetExhausted)
	require.Equal(t, "tier_zero", first.Grants[0].Source)
	second, err := Explain(ctx, history, next.UseID)
	require.NoError(t, err)
	require.Equal(t, new(true), second.BudgetExhausted)
	require.Equal(t, "direct", second.PhaseCoverage)
	_, err = Explain(ctx, append(history, call), call.UseID)
	require.ErrorContains(t, err, "2 evaluations")
	_, err = Explain(ctx, history, "missing")
	require.ErrorContains(t, err, "no matching")
	incomplete, err := ExplainHistory(ctx, history, call.UseID, false)
	require.NoError(t, err)
	require.False(t, incomplete.Analysis.Complete)
	require.Contains(t, incomplete.Limitations, "audit_history_incomplete")
	call.Mode, call.Outcome = "logging", plangateaudit.OutcomeWouldDeny
	shadow, err := Explain(ctx, []plangateaudit.Content{frozen, call}, call.UseID)
	require.NoError(t, err)
	require.Equal(t, "inapplicable", shadow.PhaseCoverage)
	require.Equal(t, "would_deny", shadow.GateOutcome)
}

func TestExplainGrantCapAndAlternatives(t *testing.T) {
	for _, n := range []int{2, 8, 9} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			history, id := explainAlternativeHistory(t, n)
			got, err := Explain(context.Background(), history, id)
			require.NoError(t, err)
			require.Equal(t, n, got.Analysis.CandidateCount)
			if n > maxVariableGrants {
				require.False(t, got.Analysis.Complete)
				require.Contains(t, got.Limitations, "grant_count_exceeds_analysis_cap")
				return
			}
			require.True(t, got.Analysis.Complete)
			require.Len(t, got.Analysis.MinimalSets, n)
			for i, removal := range got.Analysis.Without {
				require.Equal(t, []string{fmt.Sprintf("g%d", i+1)}, got.Analysis.MinimalSets[i])
				require.Equal(t, "covered", removal.Coverage)
			}
		})
	}
}

func explainAlternativeHistory(t testing.TB, n int) ([]plangateaudit.Content, string) {
	t.Helper()
	read, err := permsurface.NewPermHandle("list", "widget")
	require.NoError(t, err)
	var history []plangateaudit.Content
	for i := range n {
		prior := Plan{Phases: []Phase{{
			Permissions: []permsurface.Handle{read}, Max: MaxSpec{Count: i + 2},
		}}}
		grant := explainRecord(prior, plangateaudit.EventPhaseApproved)
		grant.Provenance = "plan_gate:approved"
		history = append(history, explainRecord(prior, plangateaudit.EventPlanApproved), grant)
	}
	current := Plan{Phases: []Phase{
		{Permissions: []permsurface.Handle{read}, Max: MaxSpec{Count: 1}},
	}}
	call := explainRecord(current, plangateaudit.EventGateAllowed)
	call.UseID, call.Mode, call.Handle, call.Outcome = "read-1", "enforcing", read.String(), plangateaudit.OutcomeAllow
	return append(history, explainRecord(current, plangateaudit.EventPlanApproved), call), call.UseID
}

func TestExplainMinimalMasks(t *testing.T) {
	require.Equal(t, []int{0}, minimalMasks([]string{coverageDirect}, 0))
	require.Empty(t, minimalMasks([]string{coverageMissing}, 0))
	require.Empty(t, minimalMasks([]string{coverageUnknown, coverageDirect}, 1))
	require.Equal(t, []int{1, 2}, minimalMasks([]string{coverageMissing, coverageDirect, coverageCarried, coverageDirect}, 2))
}

func BenchmarkExplainAttribution(b *testing.B) {
	for _, tc := range []struct {
		name                 string
		grants, priorRecords int
	}{
		{"one", 1, 0}, {"four", 4, 0}, {"eight", 8, 0},
		{"above_cap", 9, 0}, {"long_history", 4, 5000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			history, id := explainAlternativeHistory(b, tc.grants)
			background := make([]plangateaudit.Content, tc.priorRecords)
			for i := range background {
				background[i] = plangateaudit.Content{Event: plangateaudit.EventGateAllowed, Outcome: plangateaudit.OutcomeAllow}
			}
			history = append(background, history...)
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Explain(ctx, history, id); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
