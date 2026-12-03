// pkg/memory/httpsrv/documentwrite_test.go — the server's check on a
// document_revision write.
//
// A document has no head entry: revision N+1 is a new append-only entry at an
// ID derived from the name and N+1, so "write only if unchanged" is "create
// N+1 only if it does not exist yet", which Local.Put's append-only check
// already decides. What this server adds is everything Local.Put cannot know
// about this Kind: that the content is a valid revision, that it sits at its
// own derived ID, that its author is the session whose token wrote it, and that
// it follows an existing revision rather than skipping ahead.
//
// Same white-box harness as httpsrv_poolwrite_test.go.
package httpsrv

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
)

const docPool = "?pool=dossier:d-1"

func newDocumentHandler(t *testing.T) *handler {
	t.Helper()
	return newHandlerWithPools(t, stubPools{writeDocumentGrants: []string{"dossier:d-1"}})
}

// handBuiltRevision assembles a revision Entry WITHOUT NewEntry's validation,
// so a test can send the server content NewEntry would never produce.
func handBuiltRevision(t *testing.T, id string, c documentrevision.Content) memory.Entry {
	t.Helper()
	return memory.Entry{
		Kind:      documentrevision.KindName,
		ID:        id,
		CreatedAt: time.Now().UTC(),
		Content:   mustJSON(t, c),
	}
}

func validContent(name string, revision int, text string) documentrevision.Content {
	return documentrevision.Content{
		Name:     name,
		Revision: revision,
		Text:     text,
		Author:   documentrevision.Author{Session: tokenSessionRef, AgentClass: "default/dossier", Subject: "user:alice"},
	}
}

// poolRevisions lists the pool's stored revisions, keyed by ID.
func poolRevisions(t *testing.T, h *handler) map[string]documentrevision.Content {
	t.Helper()
	out := map[string]documentrevision.Content{}
	for _, e := range listEntries(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool) {
		c, err := documentrevision.Decode(e)
		require.NoError(t, err)
		out[e.ID] = c
	}
	return out
}

func TestDocumentWriteHappyPath(t *testing.T) {
	h := newDocumentHandler(t)

	code1, body1 := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 1, "first"))
	code2, body2 := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 2, "second"))

	require.Equal(t, http.StatusCreated, code1, body1)
	require.Equal(t, http.StatusCreated, code2, body2)
	got := poolRevisions(t, h)
	require.Len(t, got, 2)
	assert.Equal(t, "first", got[documentrevision.EntryID("lore", 1)].Text)
	assert.Equal(t, "second", got[documentrevision.EntryID("lore", 2)].Text)
}

// Two writers both read revision 1 and both write revision 2: the second
// finds a different revision 2 already stored and is refused, and the stored
// one is untouched.
func TestDocumentWriteStaleBaseConflicts(t *testing.T) {
	h := newDocumentHandler(t)
	postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 1, "first"))
	postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 2, "theirs"))

	code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 2, "mine"))

	assert.Equal(t, http.StatusConflict, code)
	assert.NotContains(t, body, "theirs", "a refusal must never carry document text")
	assert.NotContains(t, body, "mine", "a refusal must never carry document text")
	assert.Equal(t, "theirs", poolRevisions(t, h)[documentrevision.EntryID("lore", 2)].Text,
		"the stored revision must be the first writer's")
}

// A retry of the very same revision (a lost response, say) is answered with
// the stored entry, not a conflict, and stores nothing twice.
func TestDocumentWriteRetryIsIdempotent(t *testing.T) {
	h := newDocumentHandler(t)
	postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 1, "first"))
	rev2 := revisionEntry(t, "lore", 2, "second")

	code1, body1 := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, rev2)
	code2, body2 := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, rev2)

	assert.Equal(t, http.StatusCreated, code1, body1)
	assert.Equal(t, http.StatusCreated, code2, body2)
	got := poolRevisions(t, h)
	assert.Len(t, got, 2, "revision 1 and one revision 2")
	assert.Equal(t, "second", got[documentrevision.EntryID("lore", 2)].Text)
}

// Revision 3 when only revision 1 exists would leave a hole that Latest's
// contiguity assumption cannot see past. Refused 409 like a stale write, and
// the refusal reaches a client as ErrDocumentRevisionGap.
func TestDocumentWriteSkippingAheadIsRefused(t *testing.T) {
	h := newDocumentHandler(t)
	postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 1, "first"))

	code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 3, "third"))
	assert.Equal(t, http.StatusConflict, code)
	assert.NotContains(t, body, "third", "a refusal must never carry document text")
	assert.NotContains(t, poolRevisions(t, h), documentrevision.EntryID("lore", 3), "nothing may be stored")

	// Across the wire, through the real client.
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := httpclient.New(srv.URL, poolWriteTok)
	_, err := c.PutToPool(context.Background(),
		memory.Scope{Kind: "session", ID: tokenSessionRef}, memory.Scope{Kind: "resource", ID: "dossier:d-1"},
		revisionEntry(t, "lore", 3, "third"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, documentrevision.ErrDocumentRevisionGap), "got %v", err)
	status, ok := httpclient.StatusCode(err)
	assert.True(t, ok)
	assert.Equal(t, http.StatusConflict, status)
}

// Revision 2 with no revision 1 at all is a gap too.
func TestDocumentWriteFirstRevisionMustBeOne(t *testing.T) {
	h := newDocumentHandler(t)

	code, _ := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 2, "second"))
	assert.Equal(t, http.StatusConflict, code)
	assert.Empty(t, poolRevisions(t, h))
}

// A stale write and a gap both answer 409, and what a client receives for
// each is pinned here: the gap is rebuilt as ErrDocumentRevisionGap, the stale
// write is not (memory.ErrAppendOnlyConflict does not cross the wire), and
// both report status 409 through httpclient.StatusCode.
func TestDocumentWriteConflictsReachAClientAs409(t *testing.T) {
	h := newDocumentHandler(t)
	postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 1, "first"))
	postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 2, "theirs"))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := httpclient.New(srv.URL, poolWriteTok)
	put := func(e memory.Entry) error {
		_, err := c.PutToPool(context.Background(),
			memory.Scope{Kind: "session", ID: tokenSessionRef}, memory.Scope{Kind: "resource", ID: "dossier:d-1"}, e)
		return err
	}

	stale := put(revisionEntry(t, "lore", 2, "mine"))
	require.Error(t, stale)
	status, ok := httpclient.StatusCode(stale)
	assert.True(t, ok)
	assert.Equal(t, http.StatusConflict, status)
	assert.False(t, errors.Is(stale, documentrevision.ErrDocumentRevisionGap), "a stale write is not a gap")

	gap := put(revisionEntry(t, "lore", 4, "fourth"))
	require.Error(t, gap)
	status, ok = httpclient.StatusCode(gap)
	assert.True(t, ok)
	assert.Equal(t, http.StatusConflict, status)
	assert.True(t, errors.Is(gap, documentrevision.ErrDocumentRevisionGap))
}

// The ID is the claim Local.Put's append-only check is keyed on, so it must be
// the one the content derives; otherwise revision 3's text could sit at
// revision 2's ID.
func TestDocumentWriteIDMustMatchContent(t *testing.T) {
	h := newDocumentHandler(t)
	postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool, revisionEntry(t, "lore", 1, "first"))

	code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
		handBuiltRevision(t, documentrevision.EntryID("lore", 2), validContent("lore", 3, "third")))
	assert.Equal(t, http.StatusBadRequest, code, body)

	code, body = postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
		memory.Entry{Content: mustJSON(t, validContent("lore", 2, "second"))})
	assert.Equal(t, http.StatusBadRequest, code, "a server-minted ID is not the derived one either; body=%s", body)
	assert.Len(t, poolRevisions(t, h), 1)
}

// The author is the session whose token wrote the revision, never what the
// body claims.
func TestDocumentWriteAuthorSessionMustBeTheToken(t *testing.T) {
	h := newDocumentHandler(t)
	c := validContent("lore", 1, "first")
	c.Author.Session = "default/other"

	code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
		handBuiltRevision(t, documentrevision.EntryID("lore", 1), c))
	assert.Equal(t, http.StatusForbidden, code)
	assert.NotContains(t, body, "first")
	assert.Empty(t, poolRevisions(t, h))
}

// The class and the acting subject cannot be checked against the bearer, but
// an author missing either is refused rather than stored with a gap.
func TestDocumentWriteRequiresAClassAndASubject(t *testing.T) {
	for name, blank := range map[string]func(*documentrevision.Author){
		"no agent class":     func(a *documentrevision.Author) { a.AgentClass = "" },
		"no acting subject":  func(a *documentrevision.Author) { a.Subject = "" },
		"neither of the two": func(a *documentrevision.Author) { a.AgentClass, a.Subject = "", "" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newDocumentHandler(t)
			c := validContent("lore", 1, "first")
			blank(&c.Author)

			code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
				handBuiltRevision(t, documentrevision.EntryID("lore", 1), c))
			assert.Equal(t, http.StatusBadRequest, code, body)
			assert.NotContains(t, body, "first")
			assert.Empty(t, poolRevisions(t, h))
		})
	}
}

// A component token carries no session, so nothing can vouch for the author:
// refused, even when the content names the URL's session.
func TestDocumentWriteRefusesACallerWithNoTokenSession(t *testing.T) {
	h := newDocumentHandler(t)
	h.reg.SetChannelsdToken("tok-channelsd")
	body, err := json.Marshal(revisionEntry(t, "lore", 1, "first"))
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost,
		"/memory/"+documentrevision.KindName+"/"+poolWriteNS+"/"+poolWriteSess+docPool, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer tok-channelsd")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Empty(t, poolRevisions(t, h))
}

func TestDocumentWriteRefusesOversizeText(t *testing.T) {
	h := newDocumentHandler(t)

	code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
		handBuiltRevision(t, documentrevision.EntryID("lore", 1),
			validContent("lore", 1, strings.Repeat("x", documentrevision.MaxTextBytes+1))))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Less(t, len(body), 1024, "a refusal must not echo the text back")
	assert.Empty(t, poolRevisions(t, h))
}

func TestDocumentWriteRefusesOversizeSummary(t *testing.T) {
	h := newDocumentHandler(t)
	c := validContent("lore", 1, "first")
	c.Summary = strings.Repeat("s", documentrevision.MaxSummaryBytes+1)

	code, _ := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
		handBuiltRevision(t, documentrevision.EntryID("lore", 1), c))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Empty(t, poolRevisions(t, h))
}

func TestDocumentWriteRefusesBadName(t *testing.T) {
	h := newDocumentHandler(t)

	code, _ := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
		handBuiltRevision(t, documentrevision.EntryID("Lore", 1), validContent("Lore", 1, "first")))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Empty(t, poolRevisions(t, h))
}

// Content that is not a revision at all is a 400, not a fault.
func TestDocumentWriteRefusesUndecodableContent(t *testing.T) {
	h := newDocumentHandler(t)

	code, _ := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, docPool,
		memory.Entry{ID: documentrevision.EntryID("lore", 1), Content: []byte(`"just a string"`)})
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Empty(t, poolRevisions(t, h))
}
