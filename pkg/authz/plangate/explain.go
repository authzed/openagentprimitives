package plangate

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/authz/permsurface"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

// Explanation reports what was recorded and what can be reconstructed for one
// evaluation. Its fields deliberately exclude raw audit records.
type Explanation struct {
	UseID           string        `json:"useID"`
	Mode            string        `json:"mode"`
	GateEvent       string        `json:"gateEvent"`
	GateOutcome     string        `json:"gateOutcome"`
	PlanDigest      string        `json:"planDigest,omitempty"`
	PhaseIndex      *int32        `json:"phaseIndex,omitempty"`
	InPlan          *bool         `json:"inPlan,omitempty"`
	InActiveCeiling *bool         `json:"inActiveCeiling,omitempty"`
	BudgetExhausted *bool         `json:"budgetExhausted,omitempty"`
	PhaseCoverage   string        `json:"phaseCoverage"`
	Grants          []Grant       `json:"grants"`
	Analysis        GrantAnalysis `json:"analysis"`
	Limitations     []string      `json:"limitations"`
}

type Grant struct {
	Ref        string `json:"ref"`
	PlanDigest string `json:"planDigest,omitempty"`
	Source     string `json:"source"`
	Fixed      bool   `json:"fixed,omitempty"`
}

type GrantAnalysis struct {
	Target          string         `json:"target"`
	Scope           string         `json:"scope"`
	Baseline        string         `json:"baseline"`
	CandidateCount  int            `json:"candidateCount"`
	MinimalSets     [][]string     `json:"minimalSets"`
	Without         []GrantRemoval `json:"without"`
	NecessaryGrants []string       `json:"necessaryGrants,omitempty"`
	Complete        bool           `json:"complete"`
}

type GrantRemoval struct {
	Grant    string `json:"grant"`
	Coverage string `json:"coverage"`
}

// Explain uses the ordered prefix immediately preceding the selected audit
// event. The result concerns phase coverage only and does not replay dispatch.
func Explain(ctx context.Context, records []plangateaudit.Content, useID string) (Explanation, error) {
	return ExplainHistory(ctx, records, useID, true)
}

// ExplainHistory also accepts a completeness signal from the storage reader.
func ExplainHistory(ctx context.Context, records []plangateaudit.Content, useID string, complete bool) (Explanation, error) {
	if strings.TrimSpace(useID) == "" {
		return Explanation{}, fmt.Errorf("a nonempty tool-use ID is required")
	}
	index, matches := 0, 0
	for i, rec := range records {
		if rec.UseID == useID && isGateEvaluation(rec) {
			index, matches = i, matches+1
		}
	}
	switch {
	case matches == 0 && !complete:
		return Explanation{}, fmt.Errorf("no matching evaluation in the readable audit history; the history is incomplete")
	case matches == 0:
		return Explanation{}, fmt.Errorf("no matching governed Plan Gate evaluation")
	case matches > 1:
		return Explanation{}, fmt.Errorf("tool-use ID matches %d evaluations; choose an ID with a single evaluation", matches)
	}
	call := records[index]
	report := Explanation{
		UseID: useID, Mode: "unknown", GateEvent: call.Event, GateOutcome: "unknown",
		PlanDigest: safeDigest(call.PlanDigest), PhaseCoverage: "unknown",
		Grants: []Grant{}, Limitations: []string{},
		Analysis: GrantAnalysis{Target: "phase_approval_coverage", Scope: "grant_records_with_other_history_fixed", Baseline: "unknown",
			MinimalSets: [][]string{}, Without: []GrantRemoval{}},
	}
	if call.Mode == "enforcing" || call.Mode == "logging" {
		report.Mode = call.Mode
	}
	switch call.Outcome {
	case plangateaudit.OutcomeAllow, plangateaudit.OutcomeDenied, plangateaudit.OutcomeWouldDeny:
		report.GateOutcome = call.Outcome
	}
	if call.PhaseIndex != nil {
		report.PhaseIndex = new(*call.PhaseIndex)
	}
	if !complete {
		report.Limitations = append(report.Limitations, "audit_history_incomplete")
		return report, nil
	}
	prefix := records[:index]
	plan, phase, state, limitation := explainPreCall(prefix, call)
	if limitation != "" {
		report.Limitations = append(report.Limitations, limitation)
		return report, nil
	}
	ceiling, err := state.ActiveCeiling()
	if err != nil {
		report.Limitations = append(report.Limitations, "active_ceiling_unverified")
		return report, nil
	}
	if h, err := permsurface.ParseHandle(call.Handle); err == nil {
		for _, declared := range plan.Phases[phase].Permissions {
			if declared == h {
				report.InPlan = new(true)
				break
			}
		}
		if report.InPlan == nil {
			report.InPlan = new(false)
		}
		_, inCeiling := ceiling[h]
		report.InActiveCeiling = new(inCeiling)
	} else {
		report.Limitations = append(report.Limitations, "tool_handle_unverified")
	}
	report.BudgetExhausted = new(state.BudgetExhausted(phase))
	if report.Mode != "enforcing" {
		if report.Mode == "logging" {
			report.PhaseCoverage, report.Analysis.Baseline = "inapplicable", "inapplicable"
		}
		report.Limitations = append(report.Limitations, "enforcing_phase_check_unverified")
		return report, nil
	}
	if *report.BudgetExhausted || (report.InActiveCeiling != nil && !*report.InActiveCeiling) {
		report.Limitations = append(report.Limitations, "phase_coverage_separate_from_ceiling_and_budget")
	}
	if err := analyzeGrants(ctx, &report, prefix, plan, phase, state); err != nil {
		return Explanation{}, err
	}
	if call.Event == plangateaudit.EventGateAllowed && call.Outcome == plangateaudit.OutcomeAllow &&
		report.InActiveCeiling != nil && *report.InActiveCeiling && !*report.BudgetExhausted &&
		(report.PhaseCoverage == coverageMissing || report.PhaseCoverage == coverageDenied) {
		report.Limitations = append(report.Limitations, "recorded_allow_not_explained_by_pre_call_coverage")
	}
	return report, nil
}

func isGateEvaluation(rec plangateaudit.Content) bool {
	switch rec.Event {
	case plangateaudit.EventGateAllowed:
		return rec.Handle != ""
	case plangateaudit.EventGateWouldDeny, plangateaudit.EventGateDenied,
		plangateaudit.EventCardBuilt, plangateaudit.EventAmendmentRequested:
		return true
	}
	return false
}

func safeDigest(digest string) string {
	value := strings.TrimPrefix(digest, "sha256:")
	if len(value) == 64 {
		if _, err := hex.DecodeString(value); err == nil {
			return digest
		}
	}
	return ""
}

func explainPreCall(prefix []plangateaudit.Content, call plangateaudit.Content) (Plan, int, State, string) {
	var latest string
	for _, rec := range prefix {
		if rec.Event == plangateaudit.EventPlanApproved {
			latest = rec.PlanDigest
		}
	}
	if latest != call.PlanDigest || call.PhaseIndex == nil {
		return Plan{}, 0, State{}, "historical_plan_or_phase_unverified"
	}
	plan, ok := verifiedHistoricalPlan(prefix, call.PlanDigest)
	if !ok || *call.PhaseIndex < 0 || int(*call.PhaseIndex) >= len(plan.Phases) {
		return Plan{}, 0, State{}, "historical_plan_or_phase_unverified"
	}
	state, err := Fold(plan, prefix)
	if err != nil || state.Doubtful || state.ActivePhase != int(*call.PhaseIndex) {
		return Plan{}, 0, State{}, "historical_phase_state_unverified"
	}
	return plan, state.ActivePhase, state, ""
}

func verifiedHistoricalPlan(records []plangateaudit.Content, digest string) (Plan, bool) {
	if digest == "" {
		return Plan{}, false
	}
	phases := map[int32]bool{}
	for _, rec := range records {
		if rec.Event == plangateaudit.EventPlanApproved && rec.PlanDigest == digest {
			if rec.PhaseIndex == nil || *rec.PhaseIndex < 0 {
				return Plan{}, false
			}
			phases[*rec.PhaseIndex] = true
		}
	}
	// Validate contiguity before PlanForDigest allocates by the highest index.
	for i := range len(phases) {
		if !phases[int32(i)] {
			return Plan{}, false
		}
	}
	plan, ok := PlanForDigest(records, digest)
	if !ok || plan.Digest() != digest {
		return Plan{}, false
	}
	for _, rec := range records {
		if rec.Event != plangateaudit.EventPlanApproved || rec.PlanDigest != digest {
			continue
		}
		key := plan.Phases[*rec.PhaseIndex].AuthorityKey()
		if !validAuthorityRecord(rec) || phaseFromAuthorityRecord(rec).AuthorityKey() != key ||
			(rec.PhaseKey != "" && rec.PhaseKey != key) {
			return Plan{}, false
		}
	}
	return plan, true
}
