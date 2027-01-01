package plangate

import (
	"context"
	"fmt"
	"math/bits"

	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

const (
	coverageDirect    = "direct"
	coverageCarried   = "carried"
	coverageDenied    = "denied"
	coverageMissing   = "not_covered"
	coverageUnknown   = "unresolved"
	maxVariableGrants = 8
)

// CheckPhaseApproval applies the gate's already-folded approval check. The caller
// supplies the active plan and decides whether the check applies. Read records
// lazily because direct approval and denial take precedence over carryover.
func CheckPhaseApproval(state State, plan func() Plan, phase int, records func() []plangateaudit.Content) (needs, denied, carried bool) {
	switch phaseCoverage(state, plan, phase, records) {
	case coverageDenied:
		return true, true, false
	case coverageDirect:
		return false, false, false
	case coverageCarried:
		return false, false, true
	default:
		return true, false, false
	}
}

func phaseCoverage(state State, plan func() Plan, phase int, records func() []plangateaudit.Content) string {
	if state.IsDenied(PhaseRef{PlanDigest: plan().Digest(), Index: phase}) {
		return coverageDenied
	}
	if state.PhaseApproved(phase) {
		return coverageDirect
	}
	if CarriesOver(plan(), phase, records()) {
		return coverageCarried
	}
	return coverageMissing
}

func analyzeGrants(ctx context.Context, report *Explanation, history []plangateaudit.Content, plan Plan, phase int, state State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	baseline, limitation := explainCoverage(history, plan, phase, state)
	report.PhaseCoverage = baseline
	report.Analysis.Baseline = coverageStatus(baseline)
	if baseline == coverageUnknown {
		report.Limitations = append(report.Limitations, limitation)
		return nil
	}
	key := plan.Phases[phase].AuthorityKey()
	candidates := make(map[int]int)
	verified := make(map[string]Plan)
	grantsByPhase := make(map[PhaseRef]string)
	conflictingGrants := false
	var refs []string
	for pos, rec := range history {
		if rec.Event != plangateaudit.EventPhaseApproved {
			continue
		}
		atPhase := rec.PhaseIndex != nil && int(*rec.PhaseIndex) == phase
		if !atPhase && (rec.PhaseKey == "" || rec.PhaseKey != key) {
			continue
		}
		if rec.Handle != "" {
			continue
		}
		prior, ok := verified[rec.PlanDigest]
		if !ok {
			prior, ok = verifiedHistoricalPlan(history[:pos], rec.PlanDigest)
			if ok {
				verified[rec.PlanDigest] = prior
			}
		}
		grantedKey, valid := verifiedGrantKey(history, rec, prior, phase, key)
		if !ok || !valid {
			if baseline != coverageDenied {
				report.PhaseCoverage, report.Analysis.Baseline = coverageUnknown, coverageUnknown
			}
			report.Limitations = append(report.Limitations, "historical_grant_authority_unverified")
			return nil
		}
		phaseRef := PhaseRef{PlanDigest: rec.PlanDigest, Index: int(*rec.PhaseIndex)}
		if earlier, exists := grantsByPhase[phaseRef]; exists && earlier != grantedKey {
			conflictingGrants = true
		}
		grantsByPhase[phaseRef] = grantedKey
		ref := fmt.Sprintf("g%d", len(report.Grants)+1)
		source := grantSource(rec)
		fixed := source == "standing"
		report.Grants = append(report.Grants, Grant{Ref: ref, PlanDigest: safeDigest(rec.PlanDigest), Source: source, Fixed: fixed})
		if source == "unknown" && !containsLimitation(report.Limitations, "grant_provenance_unknown") {
			report.Limitations = append(report.Limitations, "grant_provenance_unknown")
		}
		if !fixed {
			candidates[pos] = len(refs)
			refs = append(refs, ref)
		}
	}
	report.Analysis.CandidateCount = len(refs)
	if !covered(baseline) {
		return nil
	}
	if conflictingGrants {
		report.Limitations = append(report.Limitations, "superseding_grants_with_different_authority")
		return nil
	}
	if len(refs) > maxVariableGrants {
		report.Limitations = append(report.Limitations, "grant_count_exceeds_analysis_cap")
		return nil
	}
	full := 1<<len(refs) - 1
	trials := make([]string, full+1)
	trials[full] = baseline
	var trial []plangateaudit.Content
	if full > 0 {
		trial = make([]plangateaudit.Content, 0, len(history))
	}
	for mask := range full {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Fold and carryover only read the trial. Reuse its storage so a long
		// session does not allocate a second full copy for every subset.
		trial = trial[:0]
		for pos, rec := range history {
			if bit, candidate := candidates[pos]; !candidate || mask&(1<<bit) != 0 {
				trial = append(trial, rec)
			}
		}
		state, err := Fold(plan, trial)
		if err != nil || state.Doubtful || state.ActivePhase != phase {
			trials[mask] = coverageUnknown
			continue
		}
		trials[mask], _ = explainCoverage(trial, plan, phase, state)
	}
	for i, ref := range refs {
		report.Analysis.Without = append(report.Analysis.Without, GrantRemoval{Grant: ref, Coverage: coverageStatus(trials[full&^(1<<i)])})
	}
	report.Analysis.Complete = true
	for _, result := range trials {
		if result == coverageUnknown {
			report.Analysis.Complete = false
			report.Limitations = append(report.Limitations, "some_grant_trials_unresolved")
			break
		}
	}
	if report.Analysis.Complete {
		for _, removal := range report.Analysis.Without {
			if removal.Coverage != "covered" {
				report.Analysis.NecessaryGrants = append(report.Analysis.NecessaryGrants, removal.Grant)
			}
		}
	}
	for _, mask := range minimalMasks(trials, len(refs)) {
		set := make([]string, 0, bits.OnesCount(uint(mask)))
		for i, ref := range refs {
			if mask&(1<<i) != 0 {
				set = append(set, ref)
			}
		}
		report.Analysis.MinimalSets = append(report.Analysis.MinimalSets, set)
	}
	return nil
}

func validAuthorityRecord(rec plangateaudit.Content) bool {
	if len(parseHandles(rec.Ceiling)) != len(rec.Ceiling) {
		return false
	}
	for _, slot := range slotsFromRecord(rec) {
		if slot.Type == "" {
			return false
		}
	}
	return true
}

func verifiedGrantKey(history []plangateaudit.Content, rec plangateaudit.Content, prior Plan, phase int, activeKey string) (string, bool) {
	if rec.PhaseIndex == nil || *rec.PhaseIndex < 0 || int(*rec.PhaseIndex) >= len(prior.Phases) || !validAuthorityRecord(rec) {
		return "", false
	}
	index := int(*rec.PhaseIndex)
	declared := prior.Phases[index]
	declaredKey := declared.AuthorityKey()
	granted := phaseFromAuthorityRecord(rec)
	if rec.PhaseKey == "" && len(rec.Ceiling) == 0 {
		// Legacy whole-phase grants refer to their prior declaration.
		// Compare the live carryover lookup against that verified snapshot.
		var ok bool
		granted, ok = grantedPhase(history, rec, index)
		if !ok || granted.AuthorityKey() != declaredKey {
			return "", false
		}
	}
	grantedKey := granted.AuthorityKey()
	delta, _ := DiffPhase(declared, granted, index)
	if delta.Widens() || (rec.PhaseKey != "" && rec.PhaseKey != declaredKey) {
		return "", false
	}
	// The partial-approval writer keeps the declaration's key. A direct
	// match can therefore refer to authority the grant didn't record.
	if rec.PhaseKey == activeKey && grantedKey != activeKey {
		return "", false
	}
	// The carryover reader interprets an empty ceiling as legacy. A
	// partially granted modern empty ceiling cannot prove that lookup.
	if len(rec.Ceiling) == 0 && index == phase && grantedKey != declaredKey {
		return "", false
	}
	return grantedKey, true
}

func explainCoverage(history []plangateaudit.Content, plan Plan, phase int, state State) (coverage, limitation string) {
	activePlan := func() Plan { return plan }
	out := phaseCoverage(state, activePlan, phase, func() []plangateaudit.Content { return history })
	if !covered(out) {
		return out, ""
	}
	lastClear := -1
	var digest string
	if out == coverageCarried {
		digest = plan.Digest()
	}
	for i, rec := range history {
		// A foreign amendment may appear to the carryover reader as a full
		// grant. Its durable meaning is only the single allowed handle.
		if rec.Event == plangateaudit.EventPhaseApproved && rec.Handle != "" &&
			((out == coverageCarried && rec.PlanDigest != digest && rec.PhaseIndex != nil && int(*rec.PhaseIndex) == phase) ||
				(out == coverageDirect && rec.PhaseKey == plan.Phases[phase].AuthorityKey())) {
			return coverageUnknown, "carryover_may_depend_on_an_amendment"
		}
		if rec.Event == plangateaudit.EventApprovalsCleared {
			lastClear = i
		}
	}
	if lastClear < 0 {
		return out, ""
	}
	// Keep every constraint except old grants. Do not claim coverage from a
	// prior grant if the live predicate still sees it after a recorded clear.
	afterClear := make([]plangateaudit.Content, 0, len(history))
	for i, rec := range history {
		if i > lastClear || rec.Event != plangateaudit.EventPhaseApproved || rec.Handle != "" {
			afterClear = append(afterClear, rec)
		}
	}
	after, err := Fold(plan, afterClear)
	if err != nil || phaseCoverage(after, activePlan, phase, func() []plangateaudit.Content { return afterClear }) != out {
		return coverageUnknown, "coverage_depends_on_records_preceding_a_clear"
	}
	return out, ""
}

func grantSource(rec plangateaudit.Content) string {
	if rec.ApprovalAuthority != nil {
		switch rec.ApprovalAuthority.Kind {
		case plangateaudit.AuthorityGoalGroupStanding, plangateaudit.AuthorityGoalPrivateDelivery:
			return "standing"
		default:
			return "unknown"
		}
	}
	switch rec.Provenance {
	case "plan_gate:approved":
		return "human_phase"
	case "plan_gate:tier0":
		return "tier_zero"
	case "standing_authorization":
		return "standing"
	default:
		return "unknown"
	}
}

func containsLimitation(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}

func covered(result string) bool { return result == coverageDirect || result == coverageCarried }

func coverageStatus(result string) string {
	if covered(result) {
		return "covered"
	}
	return result
}

// Visit combinations by their cardinality, then lexicographically by the
// original positions. A covered or unresolved proper subset rules out a claim
// of proven minimality for the superset.
func minimalMasks(trials []string, count int) []int {
	var out []int
	var visit func(mask, next, remaining int)
	visit = func(mask, next, remaining int) {
		if remaining > 0 {
			for i := next; i <= count-remaining; i++ {
				visit(mask|(1<<i), i+1, remaining-1)
			}
			return
		}
		if !covered(trials[mask]) {
			return
		}
		if mask != 0 {
			for subset := (mask - 1) & mask; ; subset = (subset - 1) & mask {
				if covered(trials[subset]) || trials[subset] == coverageUnknown {
					return
				}
				if subset == 0 {
					break
				}
			}
		}
		out = append(out, mask)
	}
	for size := 0; size <= count; size++ {
		visit(0, 0, size)
	}
	return out
}
