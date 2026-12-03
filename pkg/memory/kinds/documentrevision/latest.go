package documentrevision

import (
	"context"
	"fmt"

	"github.com/authzed/openagentprimitives/pkg/memory"
)

// maxProbeRevision bounds the gallop so a misbehaving GetFunc that claims
// every revision exists cannot loop forever.
const maxProbeRevision = 1 << 30

// GetFunc returns the entries that exist among ids, keyed by id.
type GetFunc func(ctx context.Context, ids []string) (map[string]memory.Entry, error)

// Querier is the one memory method a revision lookup needs.
type Querier interface {
	Query(ctx context.Context, q memory.Query) (memory.QueryResult, error)
}

// LookupIn returns a GetFunc over the revisions stored in scope. Results are
// matched by ID rather than trusting the query's ID filter: a backend may drop
// a predicate it cannot apply and answer more than was asked. For the same
// reason the query carries no Limit, which on such a backend would cut the
// answer to an arbitrary few that need not include the IDs asked for.
func LookupIn(q Querier, scope memory.Scope) GetFunc {
	return func(ctx context.Context, ids []string) (map[string]memory.Entry, error) {
		res, err := q.Query(ctx, memory.Query{Scope: scope, Kinds: []string{KindName}, IDs: ids})
		if err != nil {
			return nil, err
		}
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			want[id] = true
		}
		out := make(map[string]memory.Entry, len(ids))
		for _, e := range res.Entries {
			if want[e.ID] {
				out[e.ID] = e
			}
		}
		return out, nil
	}
}

// Latest returns the highest revision of name, relying on revisions being
// contiguous from 1. It gallops (1, 2, 4, 8, …) until a revision is missing,
// then bisects between the last present and the first missing, so a document
// of n revisions costs O(log n) lookups. found is false when revision 1 does
// not exist.
func Latest(ctx context.Context, get GetFunc, name string) (memory.Entry, bool, error) {
	if err := ValidName(name); err != nil {
		return memory.Entry{}, false, err
	}
	var best memory.Entry
	probe := func(rev int) (bool, error) {
		id := EntryID(name, rev)
		got, err := get(ctx, []string{id})
		if err != nil {
			return false, err
		}
		e, ok := got[id]
		if ok {
			best = e
		}
		return ok, nil
	}

	lo, hi := 0, 1 // lo: highest known present (0 = none); hi: probe / first known missing
	for {
		ok, err := probe(hi)
		if err != nil {
			return memory.Entry{}, false, err
		}
		if !ok {
			break
		}
		lo = hi
		if hi >= maxProbeRevision {
			return memory.Entry{}, false, fmt.Errorf("documentrevision: %q has more than %d revisions", name, maxProbeRevision)
		}
		hi *= 2
	}
	if lo == 0 {
		return memory.Entry{}, false, nil
	}
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		ok, err := probe(mid)
		if err != nil {
			return memory.Entry{}, false, err
		}
		if ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	// best holds the last present probe, which is revision lo: every later
	// successful probe raised lo to that revision.
	return best, true, nil
}
