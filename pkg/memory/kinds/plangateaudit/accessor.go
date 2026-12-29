package plangateaudit

import (
	"context"
	"encoding/json"
	"time"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/internal/auditaccessor"
)

// Record appends one plan-gate entry. Unique ID per call.
//
// At is stamped here only when the caller left it zero. A caller that already
// built a record — the gate does — must pass its own At and reuse the same
// value on retry: the facade's append-only idempotency compares marshaled
// Content bytes, so re-stamping turns a safe retry into ErrAppendOnlyConflict.
func Record(ctx context.Context, m memory.Memory, scope memory.Scope, c Content) error {
	return auditaccessor.Append(ctx, m, scope, Kind{}, "plangateaudit.Record", c,
		func(c *Content) time.Time {
			if c.At.IsZero() {
				c.At = time.Now().UTC()
			}
			return c.At
		})
}

// List returns every plan-gate entry in scope (oldest-first).
//
// This is what the fold replays to rebuild approval state, spent budgets and
// denials after a runner restart, an idle-sleep re-hydrate, or a fork — which
// is why order matters and why the kind is append-only.
func List(ctx context.Context, m memory.Memory, scope memory.Scope) ([]Content, error) {
	return auditaccessor.List[Content](ctx, m, scope, Kind{}, "plangateaudit.List")
}

// ListObserved reads the same history as List and exposes the exact input rows
// to an observer recording evidence for a decision made on that history.
func ListObserved(ctx context.Context, m memory.Memory, scope memory.Scope, observe func(memory.Entry, Content)) ([]Content, bool, error) {
	return auditaccessor.ListObserved(ctx, m, scope, Kind{}, "plangateaudit.List", observe)
}

// ListForExplanation reads the same ordered log as List, but surfaces an
// incomplete read without logging any of the undecodable row contents.
func ListForExplanation(ctx context.Context, m memory.Memory, scope memory.Scope) ([]Content, bool, error) {
	records, _, complete, err := ListWithIDsForExplanation(ctx, m, scope)
	return records, complete, err
}

// ListWithIDsForExplanation also returns the durable ID for each decoded row.
func ListWithIDsForExplanation(ctx context.Context, m memory.Memory, scope memory.Scope) ([]Content, []string, bool, error) {
	result, err := m.Query(ctx, memory.Query{
		Scope: scope, Kinds: []string{Kind{}.Name()},
		OrderBy:         memory.OrderBy{Field: "createdAt"},
		OmitContentKeys: []string{"cardJSON", "phaseOutcome"},
	})
	if err != nil {
		return nil, nil, false, err
	}
	complete := !result.Truncated && !result.Partial
	var last time.Time
	records := make([]Content, 0, len(result.Entries))
	ids := make([]string, 0, len(result.Entries))
	seen := map[string]bool{}
	for _, entry := range result.Entries {
		var record Content
		if entry.Scope != scope || entry.Kind != (Kind{}).Name() ||
			json.Unmarshal(entry.Content, &record) != nil || record.Event == "" {
			complete = false
			continue
		}
		if entry.CreatedAt.IsZero() || (!last.IsZero() && !entry.CreatedAt.After(last)) {
			complete = false
		}
		last = entry.CreatedAt
		if entry.ID == "" || seen[entry.ID] {
			complete = false
		}
		seen[entry.ID] = true
		records = append(records, record)
		ids = append(ids, entry.ID)
	}
	return records, ids, complete, nil
}
