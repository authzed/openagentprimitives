package hold

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/plangateaudit"
)

const (
	evidenceAnnotation = "agentprimitives.authzed.com/plan-gate-trip-evidence"
	denialStreakSource = "tripper/plangate-denial-streak"
	maxEvidenceRows    = 64
	maxReplayCalls     = 8
)

// tripEvidence is a bounded snapshot of the exact outcomes seen by the
// operator at hold creation. It carries opaque links rather than tool input,
// tool names, or data from other sessions' records.
type tripEvidence struct {
	Version     int       `json:"version"`
	Binding     string    `json:"binding,omitempty"`
	Threshold   int       `json:"threshold"`
	Streak      int       `json:"streak"`
	ClosureSize int       `json:"closureSize"`
	Incomplete  bool      `json:"incomplete,omitempty"`
	Trigger     string    `json:"trigger,omitempty"`
	TriggerKind string    `json:"triggerKind,omitempty"`
	Rows        []tripRow `json:"rows"`
}

type tripRow struct {
	Entry   string    `json:"entry"`
	Scope   string    `json:"scope"`
	Call    string    `json:"call,omitempty"`
	At      time.Time `json:"at"`
	Created time.Time `json:"created"`
	Outcome string    `json:"outcome"`
}

func opaqueLink(scope, id string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + id))
	return hex.EncodeToString(sum[:])
}

func newTripEvidence(ctx context.Context, scope memory.Scope, threshold int) *tripEvidence {
	e := &tripEvidence{Version: 1, Threshold: threshold}
	if trigger, ok := memory.EntryBehindAppend(ctx); ok && trigger.Scope == scope && trigger.ID != "" {
		e.Trigger = opaqueLink(scope.ID, trigger.ID)
		e.TriggerKind = "other_append"
		if trigger.Kind == (plangateaudit.Kind{}).Name() {
			e.TriggerKind = "plan_gate_append"
		}
	}
	return e
}

func (e *tripEvidence) observe(scope memory.Scope) func(memory.Entry, plangateaudit.Content) {
	return func(entry memory.Entry, rec plangateaudit.Content) {
		if entry.Scope != scope || entry.Kind != (plangateaudit.Kind{}).Name() || entry.ID == "" || rec.Event == "" {
			e.Incomplete = true
			return
		}
		switch rec.Outcome {
		case plangateaudit.OutcomeAllow, plangateaudit.OutcomeDenied, plangateaudit.OutcomeWouldDeny:
		default:
			// Keep a neutral triggering append so it can still be identified.
			if rec.Outcome != "" {
				e.Incomplete = true
			}
			if opaqueLink(scope.ID, entry.ID) != e.Trigger {
				return
			}
		}
		if len(e.Rows) == maxEvidenceRows {
			e.Incomplete = true
			return
		}
		row := tripRow{Entry: opaqueLink(scope.ID, entry.ID), Scope: opaqueLink(scope.ID, ""), At: rec.At,
			Created: entry.CreatedAt, Outcome: rec.Outcome}
		if rec.UseID != "" {
			switch rec.Event {
			case plangateaudit.EventGateAllowed, plangateaudit.EventGateDenied, plangateaudit.EventGateWouldDeny,
				plangateaudit.EventCardBuilt, plangateaudit.EventAmendmentRequested:
				row.Call = opaqueLink(scope.ID, rec.UseID)
			}
		}
		e.Rows = append(e.Rows, row)
	}
}

func (e *tripEvidence) stamp(h *v1.SessionHold, streak, closureSize int) {
	e.Streak, e.ClosureSize = streak, closureSize
	e.Binding = holdBinding(h)
	if closureSize > 1 {
		sort.SliceStable(e.Rows, func(i, j int) bool { return e.Rows[i].At.Before(e.Rows[j].At) })
	}
	data, err := json.Marshal(e)
	if err != nil {
		// Evidence failure must never interfere with the operator's decision.
		h.Annotations = map[string]string{evidenceAnnotation: `{"version":1,"incomplete":true}`}
		return
	}
	h.Annotations = map[string]string{evidenceAnnotation: string(data)}
}

// Bind a snapshot to the namespaced hold and its owning session incarnation.
// This detects copied or stale metadata within the trust boundary of the CR.
func holdBinding(h *v1.SessionHold) string {
	if h.Namespace == "" || h.Name == "" || h.Spec.SessionRef.Name == "" ||
		(h.Spec.SessionRef.Namespace != "" && h.Spec.SessionRef.Namespace != h.Namespace) {
		return ""
	}
	var ownerUID string
	for _, owner := range h.OwnerReferences {
		if owner.Kind == "AgentSession" && owner.Name == h.Spec.SessionRef.Name {
			if ownerUID != "" || owner.UID == "" {
				return ""
			}
			ownerUID = string(owner.UID)
		}
	}
	if ownerUID == "" {
		return ""
	}
	return opaqueLink(h.Namespace+"/"+h.Name, ownerUID)
}
