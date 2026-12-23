package documentrevision

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
)

// fakeRevisions returns a GetFunc over a document with revisions 1..n, and a
// counter of how many times it was called.
func fakeRevisions(name string, n int) (GetFunc, *int) {
	have := map[string]memory.Entry{}
	for r := 1; r <= n; r++ {
		e, err := NewEntry(Content{Name: name, Revision: r, Text: "x"})
		if err != nil {
			panic(err)
		}
		have[e.ID] = e
	}
	calls := 0
	return func(_ context.Context, ids []string) (map[string]memory.Entry, error) {
		calls++
		out := map[string]memory.Entry{}
		for _, id := range ids {
			if e, ok := have[id]; ok {
				out[id] = e
			}
		}
		return out, nil
	}, &calls
}

func TestLatest(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 7, 8, 9, 100, 1000} {
		get, calls := fakeRevisions("lore", n)
		e, found, err := Latest(context.Background(), get, "lore")
		require.NoError(t, err)
		require.Equal(t, n > 0, found, n)
		if n > 0 {
			c, err := Decode(e)
			require.NoError(t, err)
			require.Equal(t, n, c.Revision)
		}
		require.LessOrEqual(t, *calls, 24, "lookups for n=%d", n)
	}
}

func TestLatestRefusesInvalidName(t *testing.T) {
	get, _ := fakeRevisions("lore", 1)
	_, _, err := Latest(context.Background(), get, "Bad Name")
	require.Error(t, err)
}

func TestLatestPropagatesGetError(t *testing.T) {
	boom := func(context.Context, []string) (map[string]memory.Entry, error) { return nil, context.Canceled }
	_, _, err := Latest(context.Background(), boom, "lore")
	require.ErrorIs(t, err, context.Canceled)
}

// predicateDroppingQuerier answers every entry in its store whatever IDs the
// query names, as a backend that cannot apply the filter does.
type predicateDroppingQuerier struct {
	entries []memory.Entry
	asked   []memory.Query
}

func (q *predicateDroppingQuerier) Query(_ context.Context, mq memory.Query) (memory.QueryResult, error) {
	q.asked = append(q.asked, mq)
	return memory.QueryResult{Entries: q.entries, DroppedPredicates: []string{"IDs"}, Partial: true}, nil
}

func TestLookupInMatchesByID(t *testing.T) {
	scope := memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:d-1"}
	q := &predicateDroppingQuerier{}
	for r := 1; r <= 3; r++ {
		e, err := NewEntry(Content{Name: "lore", Revision: r, Text: "x"})
		require.NoError(t, err)
		q.entries = append(q.entries, e)
	}
	other, err := NewEntry(Content{Name: "rules", Revision: 1, Text: "x"})
	require.NoError(t, err)
	q.entries = append(q.entries, other)

	want := []string{EntryID("lore", 2), EntryID("lore", 9)}
	got, err := LookupIn(q, scope)(context.Background(), want)
	require.NoError(t, err)
	require.Len(t, got, 1, "only an asked-for ID that exists comes back")
	require.Contains(t, got, EntryID("lore", 2))

	require.Len(t, q.asked, 1)
	require.Equal(t, scope, q.asked[0].Scope)
	require.Equal(t, []string{KindName}, q.asked[0].Kinds)
	require.Equal(t, want, q.asked[0].IDs)
	require.Zero(t, q.asked[0].Limit, "a limit on a backend that drops the ID filter cuts an arbitrary few")
}
