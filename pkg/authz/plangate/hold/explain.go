package hold

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
	"sort"
	"time"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

// Observation describes a visible SessionHold and its evidence for a selected
// call. A replay tests the predicate at the recorded invocation only.
type Observation struct {
	Name         string        `json:"name"`
	Source       string        `json:"source"`
	Phase        string        `json:"phase"`
	CallRelation string        `json:"callRelation"`
	CallRef      string        `json:"callRef,omitempty"`
	Replay       *StreakReplay `json:"replay,omitempty"`
	Limitation   string        `json:"limitation,omitempty"`
}

type StreakReplay struct {
	Scope       string     `json:"scope"`
	Threshold   int        `json:"threshold"`
	Streak      int        `json:"streak"`
	ClosureSize int        `json:"closureSize"`
	Trigger     string     `json:"trigger"`
	Order       []Step     `json:"order"`
	Candidates  []string   `json:"candidates"`
	MinimalSets [][]string `json:"minimalSets"`
	Complete    bool       `json:"complete"`
}

type Step struct {
	Ref       string `json:"ref"`
	Outcome   string `json:"outcome"`
	TimeGroup int    `json:"timeGroup"`
	Session   string `json:"session"`
}

// ExplainObserved uses the exact audit entry ID, not a time or tool-name
// guess. related reports whether the entry appeared in this hold snapshot.
func ExplainObserved(h *v1.SessionHold, scope, entryID string) (o Observation, related bool) {
	o = Observation{Name: h.Name, Source: "other", Phase: "pending", CallRelation: "unverified"}
	switch h.Status.Phase {
	case v1.SessionHoldPhaseActive, v1.SessionHoldPhaseReleased:
		o.Phase = h.Status.Phase
	case "":
	default:
		o.Phase = "unknown"
	}
	switch {
	case h.Spec.Source == "manual":
		o.Source, o.Limitation = "manual", "manual_hold_has_no_recorded_tool_trigger"
		return
	case h.Labels[v1.LabelCascadeOf] != "":
		o.Source, o.Limitation = "cascade", "cascade_has_no_independent_tool_trigger"
		return
	case h.Spec.Source != denialStreakSource:
		o.Limitation = "hold_source_replay_unsupported"
		return
	}
	o.Source = "denial_streak"
	raw := h.Annotations[evidenceAnnotation]
	if raw == "" {
		o.Limitation = "historical_hold_has_no_trip_snapshot"
		return
	}
	var e tripEvidence
	if len(raw) > 64*1024 || json.Unmarshal([]byte(raw), &e) != nil || e.Version != 1 || len(e.Rows) > maxEvidenceRows {
		o.Limitation = "invalid_trip_snapshot"
		return
	}
	var selected int
	if entryID != "" {
		id := opaqueLink(scope, entryID)
		for i, row := range e.Rows {
			if row.Entry == id && row.Scope == opaqueLink(scope, "") {
				selected = i
				related = true
				break
			}
		}
	}
	if e.Incomplete || !validTrip(e, h) {
		o.Limitation = "incomplete_or_inconsistent_trip_snapshot"
		return o, false
	}
	r, limitation := replayTrip(e)
	o.Replay, o.Limitation = &r, limitation
	if entryID != "" {
		o.CallRelation = "not_in_observed_inputs"
	}
	if related {
		o.CallRelation = "observed_input"
		row := e.Rows[selected]
		o.CallRef = r.Order[selected].Ref
		switch {
		case row.Entry == e.Trigger:
			o.CallRelation = "triggering_append"
		case replayStreak(e, func(i int) bool { return i == selected }) < e.Streak &&
			(row.Outcome == plangateaudit.OutcomeDenied || row.Outcome == plangateaudit.OutcomeWouldDeny):
			o.CallRelation = "contributing_denial"
		}
	}
	return
}

func validTrip(e tripEvidence, h *v1.SessionHold) bool {
	if e.Binding == "" || e.Binding != holdBinding(h) {
		return false
	}
	if e.Threshold < 1 || e.Streak < e.Threshold || e.ClosureSize < 1 || len(e.Rows) == 0 {
		return false
	}
	if h.Name != fmt.Sprintf("plangate-denial-streak-%s-%d", h.Spec.SessionRef.Name, e.Streak) {
		return false
	}
	if !isOpaqueLink(e.Trigger) || (e.TriggerKind != "plan_gate_append" && e.TriggerKind != "other_append") {
		return false
	}
	entries, calls, scopes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var last time.Time
	for _, row := range e.Rows {
		if !isOpaqueLink(row.Entry) || !isOpaqueLink(row.Scope) || entries[row.Entry] || row.Created.IsZero() || row.At.IsZero() {
			return false
		}
		if row.Call != "" {
			if !isOpaqueLink(row.Call) || calls[row.Call] {
				return false
			}
			calls[row.Call] = true
		}
		switch row.Outcome {
		case plangateaudit.OutcomeAllow, plangateaudit.OutcomeDenied, plangateaudit.OutcomeWouldDeny:
		case "":
			if row.Entry != e.Trigger {
				return false
			}
		default:
			return false
		}
		at := row.Created
		if e.ClosureSize > 1 {
			at = row.At
		}
		if at.Before(last) || (e.ClosureSize == 1 && at.Equal(last)) {
			return false
		}
		last = at
		entries[row.Entry], scopes[row.Scope] = true, true
	}
	if len(scopes) > e.ClosureSize || entries[e.Trigger] != (e.TriggerKind == "plan_gate_append") {
		return false
	}
	if e.ClosureSize == 1 && !scopes[opaqueLink(h.Namespace+"/"+h.Spec.SessionRef.Name, "")] {
		return false
	}
	return replayStreak(e, nil) == e.Streak
}

func isOpaqueLink(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func replayStreak(e tripEvidence, suppress func(int) bool) int {
	records := make([]plangateaudit.Content, 0, len(e.Rows))
	for i, row := range e.Rows {
		if suppress == nil || !suppress(i) {
			records = append(records, plangateaudit.Content{Outcome: row.Outcome, At: row.At})
		}
	}
	if e.ClosureSize > 1 {
		return consecutiveDenialsAcrossClosure(records)
	}
	return consecutiveDenials(records)
}

func replayTrip(e tripEvidence) (StreakReplay, string) {
	r := StreakReplay{Scope: "denial_records_with_invocation_and_other_history_fixed", Threshold: e.Threshold, Streak: e.Streak,
		ClosureSize: e.ClosureSize, Trigger: "other_append", Candidates: []string{}, MinimalSets: [][]string{}}
	sessions := map[string]string{}
	candidateBits := map[int]int{}
	group := 0
	var last time.Time
	for i, row := range e.Rows {
		ref := fmt.Sprintf("d%d", i+1)
		session, ok := sessions[row.Scope]
		if !ok {
			session = fmt.Sprintf("s%d", len(sessions)+1)
			sessions[row.Scope] = session
		}
		if e.ClosureSize == 1 || !row.At.Equal(last) {
			group++
		}
		last = row.At
		r.Order = append(r.Order, Step{Ref: ref, Outcome: row.Outcome, TimeGroup: group, Session: session})
		if row.Entry == e.Trigger {
			r.Trigger = ref
		}
		if row.Call != "" && row.Outcome != plangateaudit.OutcomeAllow && row.Outcome != "" &&
			replayStreak(e, func(j int) bool { return i == j }) < e.Streak {
			candidateBits[i] = len(r.Candidates)
			r.Candidates = append(r.Candidates, ref)
		}
	}
	if len(r.Candidates) > maxReplayCalls {
		return r, "hold_replay_candidate_cap"
	}
	full := 1<<len(r.Candidates) - 1
	trips := make([]bool, full+1)
	predicate := NewDenialStreak(DenialStreakDeps{Threshold: e.Threshold})
	for mask := range trips {
		trips[mask] = predicate.shouldTrip(replayStreak(e, func(i int) bool {
			bit, candidate := candidateBits[i]
			return candidate && mask&(1<<bit) == 0
		}))
	}
	var masks []int
	for mask, trip := range trips {
		if !trip {
			continue
		}
		minimal := true
		// Denial removals cannot increase a streak when reset rows stay fixed.
		for i := range r.Candidates {
			if mask&(1<<i) != 0 && trips[mask&^(1<<i)] {
				minimal = false
			}
		}
		if minimal {
			masks = append(masks, mask)
		}
	}
	sort.SliceStable(masks, func(i, j int) bool {
		return bits.OnesCount(uint(masks[i])) < bits.OnesCount(uint(masks[j]))
	})
	for _, mask := range masks {
		set := []string{}
		for i, ref := range r.Candidates {
			if mask&(1<<i) != 0 {
				set = append(set, ref)
			}
		}
		r.MinimalSets = append(r.MinimalSets, set)
	}
	r.Complete = true
	return r, ""
}
