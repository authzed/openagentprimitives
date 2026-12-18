package inmem_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
	meminmem "github.com/authzed/openagentprimitives/pkg/memory/inmem"
	searchinmem "github.com/authzed/openagentprimitives/pkg/memory/search/inmem"

	// The provider reads the Kind registry; these register the kinds the
	// tests store.
	_ "github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	_ "github.com/authzed/openagentprimitives/pkg/memory/kinds/observation"
)

func TestInmemProvider_Name(t *testing.T) {
	p := searchinmem.New(meminmem.NewBackend())
	assert.Equal(t, "inmem", p.Name())
}

func TestInmemProvider_Capabilities(t *testing.T) {
	p := searchinmem.New(meminmem.NewBackend())
	caps := p.SearchCapabilities()
	assert.False(t, caps.TextSearch)
	assert.False(t, caps.VectorSearch)
	assert.True(t, caps.TagFilters)
	assert.True(t, caps.TimeRange)
}

func TestInmemProvider_SearchReturnsBackendEntries(t *testing.T) {
	b := meminmem.NewBackend()
	scope := memory.Scope{Kind: "session", ID: "ns/a"}
	require.NoError(t, b.Put(context.Background(), memory.Entry{
		Scope: scope, Kind: "turn", ID: "turn-1", Tags: []string{"role:user"},
	}))
	require.NoError(t, b.Put(context.Background(), memory.Entry{
		Scope: scope, Kind: "turn", ID: "turn-2", Tags: []string{"role:assistant"},
	}))

	p := searchinmem.New(b)
	res, err := p.Search(context.Background(), memory.SearchRequest{
		Scopes: []memory.Scope{scope},
		Kinds:  []string{"turn"},
		Limit:  10,
	})
	require.NoError(t, err)
	assert.Len(t, res.Entries, 2)
	for _, se := range res.Entries {
		assert.Equal(t, 1.0, se.Score)
		assert.Equal(t, "inmem", se.Source)
	}
}

func TestInmemProvider_SearchMultipleScopes(t *testing.T) {
	b := meminmem.NewBackend()
	s1 := memory.Scope{Kind: "session", ID: "ns/a"}
	s2 := memory.Scope{Kind: "session", ID: "ns/b"}
	require.NoError(t, b.Put(context.Background(), memory.Entry{
		Scope: s1, Kind: "turn", ID: "turn-1",
	}))
	require.NoError(t, b.Put(context.Background(), memory.Entry{
		Scope: s2, Kind: "turn", ID: "turn-2",
	}))

	p := searchinmem.New(b)
	res, err := p.Search(context.Background(), memory.SearchRequest{
		Scopes: []memory.Scope{s1, s2},
		Kinds:  []string{"turn"},
		Limit:  10,
	})
	require.NoError(t, err)
	assert.Len(t, res.Entries, 2)
}

func TestInmemProvider_IndexNoOp(t *testing.T) {
	p := searchinmem.New(meminmem.NewBackend())
	assert.NoError(t, p.Index(context.Background(), memory.Scope{}, "", "", nil))
	assert.NoError(t, p.DeleteIndex(context.Background(), memory.Scope{}, "", ""))
	assert.NoError(t, p.DeleteScopeIndex(context.Background(), memory.Scope{}))
}

func TestInmemProvider_SearchHonoursExcludeKinds(t *testing.T) {
	b := meminmem.NewBackend()
	scope := memory.Scope{Kind: "session", ID: "ns/a"}
	ctx := context.Background()
	require.NoError(t, b.Put(ctx, memory.Entry{Scope: scope, Kind: "document_revision", ID: "docrev-1"}))
	require.NoError(t, b.Put(ctx, memory.Entry{Scope: scope, Kind: "observation", ID: "obs-1"}))
	p := searchinmem.New(b)

	res, err := p.Search(ctx, memory.SearchRequest{
		Scopes: []memory.Scope{scope}, ExcludeKinds: []string{"document_revision"}, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, res.Entries, 1)
	assert.Equal(t, "obs-1", res.Entries[0].Entry.ID)

	// The exclusion wins over a Kinds list that names the kind too.
	res, err = p.Search(ctx, memory.SearchRequest{
		Scopes: []memory.Scope{scope}, Kinds: []string{"document_revision"},
		ExcludeKinds: []string{"document_revision"}, Limit: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, res.Entries)
}

// The exclusion must not eat the limit: excluded rows are dropped before the
// cap, so the limit counts only what is returned.
func TestInmemProvider_ExcludeKindsDoesNotConsumeLimit(t *testing.T) {
	b := meminmem.NewBackend()
	scope := memory.Scope{Kind: "session", ID: "ns/a"}
	ctx := context.Background()
	for _, id := range []string{"docrev-1", "docrev-2", "docrev-3"} {
		require.NoError(t, b.Put(ctx, memory.Entry{Scope: scope, Kind: "document_revision", ID: id}))
	}
	require.NoError(t, b.Put(ctx, memory.Entry{Scope: scope, Kind: "observation", ID: "obs-1"}))
	res, err := searchinmem.New(b).Search(ctx, memory.SearchRequest{
		Scopes: []memory.Scope{scope}, ExcludeKinds: []string{"document_revision"}, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, res.Entries, 1)
	assert.Equal(t, "obs-1", res.Entries[0].Entry.ID)
}

// recordingBackend counts what each Query asked for and what it handed back,
// so a test can tell a bounded, pre-filtered read from a whole-scope scan.
type recordingBackend struct {
	memory.Backend
	queries []memory.Query
	fetched []memory.Entry
}

func (r *recordingBackend) Query(ctx context.Context, q memory.Query) (memory.QueryResult, error) {
	res, err := r.Backend.Query(ctx, q)
	r.queries = append(r.queries, q)
	r.fetched = append(r.fetched, res.Entries...)
	return res, err
}

func putAt(t *testing.T, b memory.Backend, scope memory.Scope, kind, id string, at time.Time) {
	t.Helper()
	require.NoError(t, b.Put(context.Background(), memory.Entry{Scope: scope, Kind: kind, ID: id, CreatedAt: at}))
}

func ids(entries []memory.ScoredEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Entry.ID)
	}
	return out
}

// With more rows than the limit and the exclusion on (as Local.Search always
// sets it), the answer is the newest entries, newest first — what the search
// returned before any kind was excluded — and the backend read is bounded.
func TestInmemProvider_ExcludeKindsKeepsNewestFirstAndBoundsTheRead(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	scope := memory.Scope{Kind: "session", ID: "ns/a"}
	rec := &recordingBackend{Backend: meminmem.NewBackend()}
	for i := range 50 {
		putAt(t, rec.Backend, scope, "observation", fmt.Sprintf("obs-%02d", i), base.Add(time.Duration(i)*time.Minute))
	}

	res, err := searchinmem.New(rec).Search(context.Background(), memory.SearchRequest{
		Scopes: []memory.Scope{scope}, ExcludeKinds: []string{"document_revision"}, Limit: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"obs-49", "obs-48", "obs-47", "obs-46", "obs-45"}, ids(res.Entries))
	for _, q := range rec.queries {
		assert.Positive(t, q.Limit, "a bounded search must not issue an unbounded backend read")
		assert.LessOrEqual(t, q.Limit, 5)
	}
	assert.LessOrEqual(t, len(rec.fetched), 5, "the backend handed back more rows than the search can return")
}

// Excluded rows newer than everything wanted must neither crowd the wanted
// rows out of the limit nor be read from the backend at all.
func TestInmemProvider_ExcludedRowsAreNotFetchedAndCannotCrowdOut(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	scope := memory.Scope{Kind: "resource", ID: "dossier:1"}
	rec := &recordingBackend{Backend: meminmem.NewBackend()}
	for i := range 10 {
		putAt(t, rec.Backend, scope, "observation", fmt.Sprintf("obs-%02d", i), base.Add(time.Duration(i)*time.Minute))
	}
	for i := range 20 {
		putAt(t, rec.Backend, scope, "document_revision", fmt.Sprintf("docrev-%02d", i), base.Add(time.Hour+time.Duration(i)*time.Minute))
	}

	res, err := searchinmem.New(rec).Search(context.Background(), memory.SearchRequest{
		Scopes: []memory.Scope{scope}, ExcludeKinds: []string{"document_revision"}, Limit: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"obs-09", "obs-08", "obs-07", "obs-06", "obs-05"}, ids(res.Entries))
	for _, e := range rec.fetched {
		assert.NotEqual(t, "document_revision", e.Kind, "an excluded entry was read from the backend: %s", e.ID)
	}
}
