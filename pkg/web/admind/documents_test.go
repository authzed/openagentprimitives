package admind_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/web/admind"
)

const (
	docAdmin    = "user:YWRtaW4" // holds every platform permission in newTestAdmind
	docNonAdmin = "user:bm9wZQ"
)

// putRevision writes one revision of a document into a resource's pool.
func putRevision(t *testing.T, a *admind.Admind, resource string, c documentrevision.Content, at time.Time) {
	t.Helper()
	scope, err := memory.ParseResourceRef(resource)
	require.NoError(t, err)
	e, err := documentrevision.NewEntry(c)
	require.NoError(t, err)
	e.Scope = scope
	e.CreatedAt = at
	_, err = a.Memory().Put(context.Background(), e)
	require.NoError(t, err)
}

func docAuthor(who string) documentrevision.Author {
	return documentrevision.Author{Session: "default/" + who, AgentClass: "learner", Subject: "user:" + who + "@example.com"}
}

func getDocs(t *testing.T, a *admind.Admind, path string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, a.Handler(), http.MethodGet, path, "test-token", docAdmin, "")
}

func newDocsAdmind(t *testing.T) *admind.Admind {
	t.Helper()
	return newTestAdmind(t, fake.NewClientBuilder().WithScheme(newScheme(t)).Build())
}

func TestDocumentsListGroupsByResourceAndName(t *testing.T) {
	a := newDocsAdmind(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	put := func(res, name string, rev int, who string, min int) {
		putRevision(t, a, res, documentrevision.Content{Name: name, Revision: rev, Text: "SECRET-BODY " + name, Author: docAuthor(who)},
			t0.Add(time.Duration(min)*time.Minute))
	}
	put("dossier:acme", "lore", 1, "ann", 1)
	put("dossier:acme", "lore", 2, "bob", 2)
	put("dossier:acme", "lore", 3, "cy", 5)
	put("dossier:acme", "rules", 1, "ann", 3)
	put("dossier:globex", "lore", 1, "bob", 4)
	put("dossier:globex", "lore", 2, "dee", 6)

	w := getDocs(t, a, "/admin/v1/documents")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "SECRET-BODY", "the list must carry no text")
	assert.NotContains(t, w.Body.String(), `"text"`)

	var resp struct {
		Documents []struct {
			Resource  string                  `json:"resource"`
			Name      string                  `json:"name"`
			Revision  int                     `json:"revision"`
			UpdatedAt time.Time               `json:"updatedAt"`
			Author    documentrevision.Author `json:"author"`
		} `json:"documents"`
		Truncated bool `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.False(t, resp.Truncated)
	require.Len(t, resp.Documents, 3)
	// Most recently updated first: globex/lore (min 6), acme/lore (5), acme/rules (3).
	d := resp.Documents
	assert.Equal(t, "dossier:globex", d[0].Resource)
	assert.Equal(t, "lore", d[0].Name)
	assert.Equal(t, 2, d[0].Revision)
	assert.Equal(t, "default/dee", d[0].Author.Session)
	assert.True(t, d[0].UpdatedAt.Equal(t0.Add(6*time.Minute)))
	assert.Equal(t, "dossier:acme", d[1].Resource)
	assert.Equal(t, "lore", d[1].Name)
	assert.Equal(t, 3, d[1].Revision)
	assert.Equal(t, "user:cy@example.com", d[1].Author.Subject)
	assert.Equal(t, "dossier:acme", d[2].Resource)
	assert.Equal(t, "rules", d[2].Name)
	assert.Equal(t, 1, d[2].Revision)
}

func TestDocumentsListReportsTruncation(t *testing.T) {
	defer admind.SetDocumentsMaxScan(3)()
	a := newDocsAdmind(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for rev := 1; rev <= 5; rev++ {
		putRevision(t, a, "dossier:acme", documentrevision.Content{Name: "lore", Revision: rev, Text: "x", Author: docAuthor("ann")},
			t0.Add(time.Duration(rev)*time.Minute))
	}
	w := getDocs(t, a, "/admin/v1/documents")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp documentsListResp
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.Truncated, "5 entries against a scan bound of 3")
	require.Len(t, resp.Documents, 1)
	assert.Equal(t, 5, resp.Documents[0].Revision, "the scan is newest-first, so the newest survive the cut")
}

type documentsListResp struct {
	Documents []struct {
		Resource string `json:"resource"`
		Name     string `json:"name"`
		Revision int    `json:"revision"`
	} `json:"documents"`
	Truncated bool `json:"truncated"`
	Skipped   int  `json:"skipped"`
}

func TestDocumentsListEmpty(t *testing.T) {
	w := getDocs(t, newDocsAdmind(t), "/admin/v1/documents")
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"documents":[],"truncated":false}`, w.Body.String())
}

func TestDocumentsListSkipsAndCountsUndecodableEntries(t *testing.T) {
	a := newDocsAdmind(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	putRevision(t, a, "dossier:acme", documentrevision.Content{Name: "lore", Revision: 1, Text: "x", Author: docAuthor("ann")}, t0)
	_, err := a.Memory().Put(context.Background(), memory.Entry{
		Scope: memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:acme"},
		Kind:  documentrevision.KindName, ID: "docrev-broken", CreatedAt: t0,
		Content: json.RawMessage(`"not an object"`),
	})
	require.NoError(t, err)

	w := getDocs(t, a, "/admin/v1/documents")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp documentsListResp
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Documents, 1)
	assert.Equal(t, 1, resp.Skipped)
}

func TestDocumentDetailNewestFirstWithAuthorAndText(t *testing.T) {
	a := newDocsAdmind(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, who := range []string{"ann", "bob", "cy"} {
		putRevision(t, a, "dossier:acme", documentrevision.Content{
			Name: "lore", Revision: i + 1, Text: "text of " + who, Summary: "by " + who, Author: docAuthor(who),
		}, t0.Add(time.Duration(i)*time.Minute))
	}
	// Another document on the same resource and the same name elsewhere must not leak in.
	putRevision(t, a, "dossier:acme", documentrevision.Content{Name: "rules", Revision: 1, Text: "rules text", Author: docAuthor("ann")}, t0)
	putRevision(t, a, "dossier:globex", documentrevision.Content{Name: "lore", Revision: 1, Text: "globex text", Author: docAuthor("ann")}, t0)

	w := getDocs(t, a, "/admin/v1/documents/dossier:acme/lore")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		Resource  string `json:"resource"`
		Name      string `json:"name"`
		Revisions []struct {
			Revision  int                     `json:"revision"`
			CreatedAt time.Time               `json:"createdAt"`
			Summary   string                  `json:"summary"`
			Author    documentrevision.Author `json:"author"`
			Signed    bool                    `json:"signed"`
			Text      string                  `json:"text"`
		} `json:"revisions"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "dossier:acme", resp.Resource)
	assert.Equal(t, "lore", resp.Name)
	require.Len(t, resp.Revisions, 3)
	for i, want := range []struct {
		rev  int
		who  string
		text string
	}{{3, "cy", "text of cy"}, {2, "bob", "text of bob"}, {1, "ann", "text of ann"}} {
		got := resp.Revisions[i]
		assert.Equal(t, want.rev, got.Revision)
		assert.Equal(t, want.text, got.Text)
		assert.Equal(t, "by "+want.who, got.Summary)
		assert.Equal(t, docAuthor(want.who), got.Author)
		assert.False(t, got.Signed, "the in-memory test store attaches no provenance")
		assert.True(t, got.CreatedAt.Equal(t0.Add(time.Duration(want.rev-1)*time.Minute)))
	}
}

// A revision the store does not hold at all is not undecodable, so it is not
// skipped: it is counted as missing, and omitted when nothing is.
func TestDocumentDetailCountsMissingRevisions(t *testing.T) {
	a := newDocsAdmind(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, rev := range []int{1, 2, 4} {
		putRevision(t, a, "dossier:acme", documentrevision.Content{Name: "lore", Revision: rev, Text: "x", Author: docAuthor("ann")},
			t0.Add(time.Duration(rev)*time.Minute))
	}
	putRevision(t, a, "dossier:acme", documentrevision.Content{Name: "rules", Revision: 1, Text: "x", Author: docAuthor("ann")}, t0)

	var resp struct {
		Revisions []struct {
			Revision int `json:"revision"`
		} `json:"revisions"`
		Skipped int `json:"skipped"`
		Missing int `json:"missing"`
	}
	w := getDocs(t, a, "/admin/v1/documents/dossier:acme/lore")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Revisions, 3)
	assert.Equal(t, 4, resp.Revisions[0].Revision)
	assert.Equal(t, 1, resp.Missing, "revision 3 is not in the store")
	assert.Zero(t, resp.Skipped)

	w = getDocs(t, a, "/admin/v1/documents/dossier:acme/rules")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), `"missing"`, "omitted when nothing is missing")
}

func TestDocumentDetailReportsSignedWhenProvenancePresent(t *testing.T) {
	a := newDocsAdmind(t)
	scope, err := memory.ParseResourceRef("dossier:acme")
	require.NoError(t, err)
	e, err := documentrevision.NewEntry(documentrevision.Content{Name: "lore", Revision: 1, Text: "x"})
	require.NoError(t, err)
	e.Scope = scope
	e.Provenance = &memory.Provenance{}
	_, err = a.Memory().Put(context.Background(), e)
	require.NoError(t, err)

	w := getDocs(t, a, "/admin/v1/documents/dossier:acme/lore")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"signed":true`)
}

func TestDocumentDetailUnknownIs404(t *testing.T) {
	a := newDocsAdmind(t)
	putRevision(t, a, "dossier:acme", documentrevision.Content{Name: "lore", Revision: 1, Text: "x", Author: docAuthor("ann")}, time.Now())
	for _, path := range []string{
		"/admin/v1/documents/dossier:acme/nope",  // no such name
		"/admin/v1/documents/dossier:other/lore", // no such resource
	} {
		w := getDocs(t, a, path)
		assert.Equal(t, http.StatusNotFound, w.Code, path)
	}
}

func TestDocumentDetailRefusesAMalformedResource(t *testing.T) {
	a := newDocsAdmind(t)
	for _, path := range []string{
		"/admin/v1/documents/dossier/lore",       // no colon
		"/admin/v1/documents/a%2Fb:c/lore",       // '/' in the type
		"/admin/v1/documents/dossier:a%2Fb/lore", // '/' in the id
		"/admin/v1/documents/dossier:a:b/lore",   // second colon
		"/admin/v1/documents/:x/lore",            // empty type
		"/admin/v1/documents/dossier:acme/Bad",   // malformed name
		"/admin/v1/documents/dossier:acme/" + strings.Repeat("a", 64),
	} {
		w := getDocs(t, a, path)
		assert.Equal(t, http.StatusBadRequest, w.Code, path)
	}
}

func TestDocumentRoutesRequireViewAudit(t *testing.T) {
	a := newDocsAdmind(t)
	putRevision(t, a, "dossier:acme", documentrevision.Content{Name: "lore", Revision: 1, Text: "x", Author: docAuthor("ann")}, time.Now())
	h := a.Handler()
	for _, path := range []string{"/admin/v1/documents", "/admin/v1/documents/dossier:acme/lore"} {
		assert.Equal(t, http.StatusUnauthorized, do(t, h, http.MethodGet, path, "", docAdmin, "").Code, path+" without the service token")
		assert.Equal(t, http.StatusUnauthorized, do(t, h, http.MethodGet, path, "test-token", "", "").Code, path+" without a subject")
		assert.Equal(t, http.StatusForbidden, do(t, h, http.MethodGet, path, "test-token", docNonAdmin, "").Code, path+" for a non-admin")
		assert.Equal(t, http.StatusOK, do(t, h, http.MethodGet, path, "test-token", docAdmin, "").Code, path+" for an admin")
	}
	// The route rows themselves name view_audit, the permission the guard
	// tests in adminui hold the proxy to.
	seen := 0
	for _, rt := range admind.Routes() {
		if strings.HasPrefix(rt.Pattern, "/admin/v1/documents") {
			seen++
			assert.Equal(t, "view_audit", rt.Permission, rt.Pattern)
			assert.Equal(t, http.MethodGet, rt.Method, rt.Pattern)
		}
	}
	assert.Equal(t, 2, seen)
}
