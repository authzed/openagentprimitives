package memory_test

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
)

// unsearchableKind is a test-local Kind that opts out of search, standing in
// for document_revision without importing it.
type unsearchableKind struct{ fakeKind }

func (unsearchableKind) ExcludedFromSearch() bool { return true }

// recordingProvider is a SearchProvider that remembers what it was asked to
// index and what request it last searched with.
type recordingProvider struct {
	mu      sync.Mutex
	indexed []string // "<kind>/<id>"
	lastReq memory.SearchRequest
}

func (*recordingProvider) Name() string { return "recording" }
func (*recordingProvider) SearchCapabilities() memory.SearchCapabilities {
	return memory.SearchCapabilities{}
}
func (p *recordingProvider) Search(_ context.Context, req memory.SearchRequest) (memory.SearchResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastReq = req
	return memory.SearchResult{}, nil
}
func (p *recordingProvider) Index(_ context.Context, _ memory.Scope, kind, id string, _ []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.indexed = append(p.indexed, kind+"/"+id)
	return nil
}
func (*recordingProvider) DeleteIndex(context.Context, memory.Scope, string, string) error {
	return nil
}
func (*recordingProvider) DeleteScopeIndex(context.Context, memory.Scope) error { return nil }

// providerSearcher hands the request straight to one provider, as the
// composite searcher does, so the test sees exactly what a provider would.
type providerSearcher struct{ p memory.SearchProvider }

func (s providerSearcher) Search(ctx context.Context, req memory.SearchRequest) (memory.MergedSearchResult, error) {
	if _, err := s.p.Search(ctx, req); err != nil {
		return memory.MergedSearchResult{}, err
	}
	return memory.MergedSearchResult{}, nil
}

const (
	excludedKind = "xs_hidden"
	searchedKind = "xs_plain"
)

func newExcludeFixture(t *testing.T) (*memory.Local, *recordingProvider, memory.Scope) {
	t.Helper()
	t.Cleanup(memory.ResetRegistryForTest)
	memory.RegisterKind(unsearchableKind{fakeKind{name: excludedKind, prefix: "xsh-"}})
	memory.RegisterKind(fakeKind{name: searchedKind, prefix: "xsp-"})
	rec := &recordingProvider{}
	m := memory.NewLocal(inmem.NewBackend(),
		memory.WithSearchProviders(rec),
		memory.WithSearcher(providerSearcher{p: rec}))
	return m, rec, memory.Scope{Kind: "session", ID: "ns/a"}
}

func putExclude(t *testing.T, m *memory.Local, scope memory.Scope, kind, id string) {
	t.Helper()
	_, err := m.Put(memory.WithSystemApproval(context.Background(), "test"), memory.Entry{
		Scope: scope, Kind: kind, ID: id,
		CreatedAt: time.Unix(1, 0).UTC(), Content: json.RawMessage(`{"v":1}`),
	})
	require.NoError(t, err)
}

func TestKindExcludedFromSearchAndSortedList(t *testing.T) {
	t.Cleanup(memory.ResetRegistryForTest)
	memory.RegisterKind(unsearchableKind{fakeKind{name: "xs_b", prefix: "xsb-"}})
	memory.RegisterKind(unsearchableKind{fakeKind{name: "xs_a", prefix: "xsa-"}})
	memory.RegisterKind(fakeKind{name: "xs_c", prefix: "xsc-"})

	assert.True(t, memory.KindExcludedFromSearch("xs_a"))
	assert.False(t, memory.KindExcludedFromSearch("xs_c"))
	assert.False(t, memory.KindExcludedFromSearch("unregistered"))
	assert.Equal(t, []string{"xs_a", "xs_b"}, memory.SearchExcludedKinds())
}

func TestPutDoesNotIndexAnExcludedKind(t *testing.T) {
	m, rec, scope := newExcludeFixture(t)
	putExclude(t, m, scope, excludedKind, "xsh-1")
	putExclude(t, m, scope, searchedKind, "xsp-1")

	assert.Equal(t, []string{searchedKind + "/xsp-1"}, rec.indexed)
}

func TestReindexSkipsAnExcludedKind(t *testing.T) {
	m, rec, scope := newExcludeFixture(t)
	putExclude(t, m, scope, excludedKind, "xsh-1")
	putExclude(t, m, scope, searchedKind, "xsp-1")
	rec.indexed = nil

	ctx := memory.WithSystemApproval(context.Background(), "test")
	n, err := m.Reindex(ctx, scope)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{searchedKind + "/xsp-1"}, rec.indexed)
}

func TestSearchNamingAnExcludedKindIsRefused(t *testing.T) {
	m, rec, scope := newExcludeFixture(t)
	_, err := m.Search(context.Background(), memory.SearchRequest{
		Kinds: []string{searchedKind, excludedKind}, Scopes: []memory.Scope{scope},
	})
	require.ErrorIs(t, err, memory.ErrKindNotSearchable)
	assert.Empty(t, rec.lastReq.Scopes, "no provider may run for a refused request")
}

func TestSearchPassesExcludedKindsToProviders(t *testing.T) {
	m, rec, scope := newExcludeFixture(t)
	_, err := m.Search(context.Background(), memory.SearchRequest{Scopes: []memory.Scope{scope}})
	require.NoError(t, err)
	assert.Equal(t, []string{excludedKind}, rec.lastReq.ExcludeKinds)

	// A caller cannot narrow the exclusion by supplying its own list.
	_, err = m.Search(context.Background(), memory.SearchRequest{
		Scopes: []memory.Scope{scope}, ExcludeKinds: []string{"something_else"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{excludedKind}, rec.lastReq.ExcludeKinds)
}

func TestSearchExcluderIsOptional(t *testing.T) {
	t.Cleanup(memory.ResetRegistryForTest)
	memory.RegisterKind(fakeKind{name: "xs_plain2", prefix: "xp2-"})
	var k memory.Kind = fakeKind{}
	_, ok := k.(memory.SearchExcluder)
	assert.False(t, ok)
	assert.True(t, reflect.TypeOf(unsearchableKind{}).Implements(reflect.TypeOf((*memory.SearchExcluder)(nil)).Elem()))
}
