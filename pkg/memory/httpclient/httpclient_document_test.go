// pkg/memory/httpclient/httpclient_document_test.go — GetDocument and
// ListDocuments' request shape, and how a missing document comes back.
package httpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/sentinel"
)

var (
	docSession = memory.Scope{Kind: "session", ID: "ns-a/sess-a"}
	docPool    = memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:d-1"}
)

// docServer answers every request with handle and records the request line.
func docServer(t *testing.T, handle func(w http.ResponseWriter)) (*Client, *http.Request) {
	t.Helper()
	got := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = *r.Clone(context.Background())
		handle(w)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "tok"), got
}

// writeNotFound answers the way httpsrv does for a missing document: 404,
// stamped with the sentinel's code.
func writeNotFound(w http.ResponseWriter) {
	_, code, ok := sentinel.StatusAndCode(documentrevision.ErrDocumentNotFound)
	if !ok {
		panic("ErrDocumentNotFound has no wire mapping")
	}
	w.Header().Set(sentinel.Header, code)
	http.Error(w, documentrevision.ErrDocumentNotFound.Error(), http.StatusNotFound)
}

func TestGetDocument_BuildsTheURL(t *testing.T) {
	want := memory.Entry{Kind: documentrevision.KindName, ID: documentrevision.EntryID("lore", 2), Scope: docPool}
	c, got := docServer(t, func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(want) })

	e, found, err := c.GetDocument(context.Background(), docSession, docPool, "lore", 2)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, want.ID, e.ID)
	assert.Equal(t, http.MethodGet, got.Method)
	assert.Equal(t, "/memory/_document/ns-a/sess-a", got.URL.Path,
		"the path names the session the bearer authorizes, not the pool")
	assert.Equal(t, url.Values{"pool": {"dossier:d-1"}, "name": {"lore"}, "revision": {"2"}}, got.URL.Query())

	_, _, err = c.GetDocument(context.Background(), docSession, docPool, "lore", 0)
	require.NoError(t, err)
	assert.Equal(t, url.Values{"pool": {"dossier:d-1"}, "name": {"lore"}}, got.URL.Query(),
		"revision 0 means the latest, so it is not sent")
}

func TestGetDocument_MapsNotFoundToAbsent(t *testing.T) {
	c, _ := docServer(t, writeNotFound)

	e, found, err := c.GetDocument(context.Background(), docSession, docPool, "lore", 0)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, memory.Entry{}, e)
}

// A 404 the server did not identify as a missing document (an older server
// without the route, a proxy) is not an answer about the document.
func TestGetDocument_AnUnstampedNotFoundIsAnError(t *testing.T) {
	c, _ := docServer(t, func(w http.ResponseWriter) { http.Error(w, "not a memory path", http.StatusNotFound) })

	_, found, err := c.GetDocument(context.Background(), docSession, docPool, "lore", 0)
	require.Error(t, err)
	assert.False(t, found)
	status, ok := StatusCode(err)
	assert.True(t, ok)
	assert.Equal(t, http.StatusNotFound, status)
}

func TestGetDocument_OtherRefusalsAreErrors(t *testing.T) {
	c, _ := docServer(t, func(w http.ResponseWriter) { http.Error(w, "forbidden", http.StatusForbidden) })

	_, found, err := c.GetDocument(context.Background(), docSession, docPool, "lore", 0)
	require.Error(t, err)
	assert.False(t, found)
}

func TestGetDocument_RefusesASessionScopeAndANegativeRevision(t *testing.T) {
	c, got := docServer(t, func(w http.ResponseWriter) { t.Error("nothing should be sent") })

	_, _, err := c.GetDocument(context.Background(), docSession, docSession, "lore", 0)
	require.Error(t, err)
	_, _, err = c.GetDocument(context.Background(), docSession, docPool, "lore", -1)
	require.Error(t, err)
	_, err = c.ListDocuments(context.Background(), docSession, docSession)
	require.Error(t, err)
	assert.Empty(t, got.Method)
}

func TestListDocuments_BuildsTheURLAndDecodes(t *testing.T) {
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	want := []memory.DocumentSummary{{Name: "lore", Revision: 3, CreatedAt: at}, {Name: "rules", Revision: 1, CreatedAt: at}}
	c, got := docServer(t, func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(want) })

	out, err := c.ListDocuments(context.Background(), docSession, docPool)
	require.NoError(t, err)
	assert.Equal(t, want, out)
	assert.Equal(t, http.MethodGet, got.Method)
	assert.Equal(t, "/memory/_documents/ns-a/sess-a", got.URL.Path)
	assert.Equal(t, url.Values{"pool": {"dossier:d-1"}}, got.URL.Query())
}

func TestListDocuments_PropagatesErrors(t *testing.T) {
	c, _ := docServer(t, func(w http.ResponseWriter) { http.Error(w, "forbidden", http.StatusForbidden) })

	_, err := c.ListDocuments(context.Background(), docSession, docPool)
	require.Error(t, err)
}
