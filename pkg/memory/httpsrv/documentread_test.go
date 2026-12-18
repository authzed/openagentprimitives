// pkg/memory/httpsrv/documentread_test.go — reading a resource's documents.
//
// Reading needs any slot grant on the resource, proved against the read pools
// this request minted approvals for. The routes are the only reserved ones
// that take ?pool=, so the refusal cases here pin both the grant and the pool
// parameter, and that every other reserved route still refuses a pool.
//
// Same white-box harness as httpsrv_poolwrite_test.go.
package httpsrv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	meminmem "github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
)

// seedRevisions stores revisions 1..n of name straight into pool through the
// facade, bypassing the HTTP write path, so a test can give a pool documents
// that the reading session holds no write grant for. Returns the stored
// entries by revision.
func seedRevisions(t *testing.T, h *handler, pool, name string, n int) map[int]memory.Entry {
	t.Helper()
	scope, err := memory.ParseResourceRef(pool)
	require.NoError(t, err)
	out := map[int]memory.Entry{}
	for rev := 1; rev <= n; rev++ {
		e := revisionEntry(t, name, rev, name+" text "+string(rune('0'+rev)))
		e.Scope = scope
		stored, err := h.mem.Put(memory.SystemContext(context.Background(), "test-seed"), e)
		require.NoError(t, err, "seed %s revision %d", name, rev)
		out[rev] = stored
	}
	return out
}

func readRouteRaw(t *testing.T, h http.Handler, route, query string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/memory/"+route+"/"+poolWriteNS+"/"+poolWriteSess+query, nil)
	req.Header.Set("Authorization", "Bearer "+poolWriteTok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// getDocument requires a 200 and returns the decoded revision.
func getDocument(t *testing.T, h http.Handler, query string) (memory.Entry, documentrevision.Content) {
	t.Helper()
	code, body := readRouteRaw(t, h, "_document", query)
	require.Equal(t, http.StatusOK, code, "body=%s", body)
	var e memory.Entry
	require.NoError(t, json.Unmarshal([]byte(body), &e))
	c, err := documentrevision.Decode(e)
	require.NoError(t, err)
	return e, c
}

func listDocuments(t *testing.T, h http.Handler, query string) []memory.DocumentSummary {
	t.Helper()
	code, body := readRouteRaw(t, h, "_documents", query)
	require.Equal(t, http.StatusOK, code, "body=%s", body)
	var out []memory.DocumentSummary
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	return out
}

func TestGetDocumentLatestAndByRevision(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	seeded := seedRevisions(t, h, "dossier:d-1", "lore", 3)

	e, c := getDocument(t, h, docPool+"&name=lore")
	assert.Equal(t, 3, c.Revision, "no revision means the latest")
	assert.Equal(t, "lore text 3", c.Text)
	assert.Equal(t, documentrevision.EntryID("lore", 3), e.ID)
	assert.Equal(t, memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:d-1"}, e.Scope)
	assert.True(t, seeded[3].CreatedAt.Equal(e.CreatedAt))

	_, c = getDocument(t, h, docPool+"&name=lore&revision=2")
	assert.Equal(t, 2, c.Revision)
	assert.Equal(t, "lore text 2", c.Text)
}

func TestGetDocumentMissingIs404(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	seedRevisions(t, h, "dossier:d-1", "lore", 3)

	code, body := readRouteRaw(t, h, "_document", docPool+"&name=notes")
	assert.Equal(t, http.StatusNotFound, code, body)
	code, body = readRouteRaw(t, h, "_document", docPool+"&name=lore&revision=9")
	assert.Equal(t, http.StatusNotFound, code, body)

	// Across the wire, a missing document is an answer, not an error.
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := httpclient.New(srv.URL, poolWriteTok)
	sess := memory.Scope{Kind: "session", ID: tokenSessionRef}
	pool := memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:d-1"}

	got, found, err := c.GetDocument(context.Background(), sess, pool, "notes", 0)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, memory.Entry{}, got)

	_, found, err = c.GetDocument(context.Background(), sess, pool, "lore", 9)
	require.NoError(t, err)
	assert.False(t, found)

	got, found, err = c.GetDocument(context.Background(), sess, pool, "lore", 0)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, documentrevision.EntryID("lore", 3), got.ID)
}

// A revision ID carries only part of the name's hash, so a read checks the
// entry it found is the named document: another name's revision at the same
// ID is "no such document", latest or by number.
func TestGetDocumentChecksTheStoredName(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	scope, err := memory.ParseResourceRef("dossier:d-1")
	require.NoError(t, err)
	e := handBuiltRevision(t, documentrevision.EntryID("lore", 1), validContent("other", 1, "other text"))
	e.Scope = scope
	_, err = h.mem.Put(memory.SystemContext(context.Background(), "test-seed"), e)
	require.NoError(t, err)

	for _, q := range []string{"&name=lore", "&name=lore&revision=1"} {
		code, body := readRouteRaw(t, h, "_document", docPool+q)
		assert.Equal(t, http.StatusNotFound, code, q)
		assert.NotContains(t, body, "other text", q)
	}
}

// A read-only slot is enough: reading a document needs any slot grant on the
// resource, not a write grant.
func TestGetDocumentNeedsOnlyAReadGrant(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	seedRevisions(t, h, "dossier:d-1", "lore", 1)

	_, c := getDocument(t, h, docPool+"&name=lore")
	assert.Equal(t, "lore text 1", c.Text)
	assert.Len(t, listDocuments(t, h, docPool), 1)

	// A write_document slot is a slot too.
	h = newHandlerWithPools(t, stubPools{writeDocumentGrants: []string{"dossier:d-1"}})
	seedRevisions(t, h, "dossier:d-1", "lore", 1)
	_, c = getDocument(t, h, docPool+"&name=lore")
	assert.Equal(t, "lore text 1", c.Text)
}

// A session with no slot on the resource cannot read its documents or learn
// their names, even when it holds slots elsewhere, and the refusal carries no
// document text.
func TestGetDocumentWithoutAGrantIsRefused(t *testing.T) {
	for name, sp := range map[string]stubPools{
		"slots on another resource": {readGrants: []string{"dossier:d-2"}, writeDocumentGrants: []string{"dossier:d-3"}},
		"no slots at all":           {},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandlerWithPools(t, sp)
			seedRevisions(t, h, "dossier:d-1", "lore", 2)

			code, body := readRouteRaw(t, h, "_document", docPool+"&name=lore")
			assert.Equal(t, http.StatusForbidden, code, body)
			assert.NotContains(t, body, "lore text", "a refused read must not carry document text")

			code, body = readRouteRaw(t, h, "_document", docPool+"&name=lore&revision=1")
			assert.Equal(t, http.StatusForbidden, code, body)
			assert.NotContains(t, body, "lore text", "a refused read must not carry document text")

			code, body = readRouteRaw(t, h, "_documents", docPool)
			assert.Equal(t, http.StatusForbidden, code, body)
			assert.NotContains(t, body, "lore", "a refused listing must not name the documents")
		})
	}
}

// Without a pools reader nothing can be proved, so nothing is served.
func TestGetDocumentIsRefusedWhenPoolsAreNotWired(t *testing.T) {
	reg := tokens.NewRegistry()
	reg.Set(memory.NamespacedName{Namespace: poolWriteNS, Name: poolWriteSess}, poolWriteTok, "")
	h := &handler{mem: memory.NewLocal(meminmem.NewBackend()), reg: reg}
	seedRevisions(t, h, "dossier:d-1", "lore", 1)

	code, body := readRouteRaw(t, h, "_document", docPool+"&name=lore")
	assert.Equal(t, http.StatusForbidden, code, body)
	assert.NotContains(t, body, "lore text")
}

// A grant set that could not be read is unknown, not empty: refused.
func TestGetDocumentIsRefusedWhenTheGrantSetCannotBeRead(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}, err: context.DeadlineExceeded})
	seedRevisions(t, h, "dossier:d-1", "lore", 1)

	code, body := readRouteRaw(t, h, "_document", docPool+"&name=lore")
	assert.Equal(t, http.StatusForbidden, code, body)
	assert.NotContains(t, body, "lore text")
}

func TestGetDocumentRequiresPool(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1", "dossier:d-2"}})
	seedRevisions(t, h, "dossier:d-1", "lore", 1)

	for _, route := range []string{"_document", "_documents"} {
		for desc, query := range map[string]string{
			"no pool":        "?name=lore",
			"two pools":      "?pool=dossier:d-1&pool=dossier:d-2&name=lore",
			"empty pool":     "?pool=&name=lore",
			"malformed pool": "?pool=dossier&name=lore",
		} {
			code, body := readRouteRaw(t, h, route, query)
			assert.Equal(t, http.StatusBadRequest, code, "%s %s: %s", route, desc, body)
			assert.NotContains(t, body, "lore text")
		}
	}
}

// The document is named once, validly, and a revision is a positive number.
func TestGetDocumentValidatesNameAndRevision(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	seedRevisions(t, h, "dossier:d-1", "lore", 1)

	for desc, query := range map[string]string{
		"no name":         "",
		"bad name":        "&name=Lore",
		"two names":       "&name=lore&name=notes",
		"zero revision":   "&name=lore&revision=0",
		"negative":        "&name=lore&revision=-1",
		"not a number":    "&name=lore&revision=two",
		"two revisions":   "&name=lore&revision=1&revision=1",
		"empty revision":  "&name=lore&revision=",
		"overflowing int": "&name=lore&revision=99999999999999999999",
	} {
		code, body := readRouteRaw(t, h, "_document", docPool+query)
		assert.Equal(t, http.StatusBadRequest, code, "%s: %s", desc, body)
	}
}

func TestGetDocumentIsGetOnly(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	for _, route := range []string{"_document", "_documents"} {
		req := httptest.NewRequest(http.MethodPost,
			"/memory/"+route+"/"+poolWriteNS+"/"+poolWriteSess+docPool+"&name=lore", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+poolWriteTok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, route)
	}
}

func TestListDocuments(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	rules := seedRevisions(t, h, "dossier:d-1", "rules", 1)
	lore := seedRevisions(t, h, "dossier:d-1", "lore", 3)
	// Another pool's documents are not this pool's.
	seedRevisions(t, h, "dossier:d-2", "other", 2)

	got := listDocuments(t, h, docPool)

	require.Len(t, got, 2)
	assert.Equal(t, "lore", got[0].Name, "sorted by name")
	assert.Equal(t, 3, got[0].Revision, "the latest revision")
	assert.True(t, lore[3].CreatedAt.Equal(got[0].CreatedAt), "the latest revision's time")
	assert.Equal(t, "rules", got[1].Name)
	assert.Equal(t, 1, got[1].Revision)
	assert.True(t, rules[1].CreatedAt.Equal(got[1].CreatedAt))

	_, body := readRouteRaw(t, h, "_documents", docPool)
	assert.NotContains(t, body, "lore text", "a listing names documents and carries no text")
}

// readSizeBackend records how many Content bytes each Query read out of the
// store, so a test can tell a listing that projects the text away from one
// that reads it and drops it.
type readSizeBackend struct {
	memory.Backend
	queries      int
	contentBytes int
}

func (b *readSizeBackend) Query(ctx context.Context, q memory.Query) (memory.QueryResult, error) {
	res, err := b.Backend.Query(ctx, q)
	b.queries++
	for _, e := range res.Entries {
		b.contentBytes += len(e.Content)
	}
	return res, err
}

// A listing reads names and revision numbers, not text. Several documents of
// several large revisions each make a listing that read the text cost
// megabytes; projected, the whole read is a few hundred bytes a revision.
func TestListDocumentsDoesNotReadRevisionText(t *testing.T) {
	backend := &readSizeBackend{Backend: meminmem.NewBackend()}
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})
	h.mem = memory.NewLocal(backend)

	scope, err := memory.ParseResourceRef("dossier:d-1")
	require.NoError(t, err)
	big := strings.Repeat("x", 200<<10)
	const docs, revisions = 3, 4
	for _, name := range []string{"alpha", "beta", "gamma"}[:docs] {
		for rev := 1; rev <= revisions; rev++ {
			e, err := documentrevision.NewEntry(documentrevision.Content{
				Name: name, Revision: rev, Text: big, Summary: "a large revision",
				Author: documentrevision.Author{Session: tokenSessionRef, AgentClass: "default/dossier", Subject: "user:alice"},
			})
			require.NoError(t, err)
			e.Scope = scope
			_, err = h.mem.Put(memory.SystemContext(context.Background(), "test-seed"), e)
			require.NoError(t, err)
		}
	}
	backend.queries, backend.contentBytes = 0, 0

	got := listDocuments(t, h, docPool)

	require.Len(t, got, docs)
	for i, name := range []string{"alpha", "beta", "gamma"} {
		assert.Equal(t, name, got[i].Name)
		assert.Equal(t, revisions, got[i].Revision)
	}
	require.Equal(t, 1, backend.queries, "one scan of the pool")
	assert.Less(t, backend.contentBytes, docs*revisions*1024,
		"the listing read %d bytes of content for %d revisions of %d bytes each: it read the text",
		backend.contentBytes, docs*revisions, len(big))
}

func TestListDocumentsEmpty(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})

	code, body := readRouteRaw(t, h, "_documents", docPool)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "[]", strings.TrimSpace(body), "an empty pool lists as an empty array, not null")
}

// Only the two document routes may take ?pool=. Every other reserved route,
// including one whose name merely starts like theirs, still refuses it.
func TestOtherReservedRoutesStillRefusePool(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}, writeGrants: []string{"dossier:d-1"}})

	for _, route := range []string{"_search", "_query", "_signal", "_kg", "_document_history", "_documentsx"} {
		req := httptest.NewRequest(http.MethodPost,
			"/memory/"+route+"/"+poolWriteNS+"/"+poolWriteSess+docPool, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+poolWriteTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s must still refuse ?pool=; body=%s", route, rec.Body.String())
		// The status alone could come from the route's own body checks; the
		// message says the pool guard is what refused it.
		assert.Contains(t, rec.Body.String(), "?pool= may only name a destination",
			"%s must be refused by the pool guard, not by something later", route)
	}
}

// The guard itself: the two document routes and the keyed route take a pool,
// and every other reserved route, including names that only start like the
// document routes, does not.
func TestPoolDestinationAllowed(t *testing.T) {
	for route, want := range map[string]bool{
		"_document":                 true,
		"_documents":                true,
		documentrevision.KindName:   true,
		"observation":               true,
		"_search":                   false,
		"_query":                    false,
		"_signal":                   false,
		"_kg":                       false,
		"_entry":                    false,
		"_document_history":         false,
		"_documentsx":               false,
		"_a_route_added_after_this": false,
	} {
		assert.Equal(t, want, poolDestinationAllowed(route), route)
	}
}

// filteringAuthorizer is a memory.Authorizer whose per-entry read filter drops
// the entries with the listed IDs, standing in for a per-caller check that
// does not admit every revision.
type filteringAuthorizer struct{ hide map[string]bool }

func (filteringAuthorizer) AuthorizePut(context.Context, memory.Entry) error { return nil }
func (a filteringAuthorizer) AuthorizeQuery(_ context.Context, entries []memory.Entry) ([]memory.Entry, error) {
	var out []memory.Entry
	for _, e := range entries {
		if !a.hide[e.ID] {
			out = append(out, e)
		}
	}
	return out, nil
}
func (filteringAuthorizer) AuthorizeDelete(context.Context, memory.Scope, string, string) error {
	return nil
}
func (filteringAuthorizer) CleanupScope(context.Context, memory.Scope) error { return nil }

// The latest revision is found by probing revision IDs in order, so a lookup
// that a per-caller filter could thin would read a hidden revision as the end
// of the document. The slot grant is what authorizes the read, so a token
// carrying a caller still sees every revision.
func TestGetDocumentSeesEveryRevisionWhateverTheCaller(t *testing.T) {
	reg := tokens.NewRegistry()
	reg.Set(memory.NamespacedName{Namespace: poolWriteNS, Name: poolWriteSess}, poolWriteTok, "alice")
	auth := filteringAuthorizer{hide: map[string]bool{documentrevision.EntryID("lore", 2): true}}
	h := &handler{mem: memory.NewLocal(meminmem.NewBackend(), memory.WithAuthorizer(auth)), reg: reg}
	WithPools(&stubPools{readGrants: []string{"dossier:d-1"}})(h)
	seedRevisions(t, h, "dossier:d-1", "lore", 3)

	_, c := getDocument(t, h, docPool+"&name=lore")
	assert.Equal(t, 3, c.Revision)
	_, c = getDocument(t, h, docPool+"&name=lore&revision=2")
	assert.Equal(t, 2, c.Revision)
	got := listDocuments(t, h, docPool)
	require.Len(t, got, 1)
	assert.Equal(t, 3, got[0].Revision)
}
