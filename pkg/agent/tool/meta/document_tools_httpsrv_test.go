package meta_test

// The document tools driven through the real memory client against the real
// memory server handler.
//
// write_document recognises "the document has moved on" from whatever the
// client hands back for a refused write, and the client hands back different
// things for the two refusals the server sends as 409: a stale write arrives as
// a bare status error, a skipped-ahead one as the gap sentinel. A fake can only
// restate what somebody believed the client returns; this file asks the client.
// If the wire mapping changes, the conflict case here fails rather than the
// model being shown a raw error string.

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/httpsrv"
	meminmem "github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/pools"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
)

// documentGrants is a pools.RelationshipReader holding one write_document slot
// grant on dossier:d-1 for the session default/s1.
type documentGrants struct{}

func (documentGrants) ReadRelationships(context.Context, pools.RelFilter) ([]authz.Relation, error) {
	return []authz.Relation{
		authz.SlotGrantRelation("dossier", "d-1", memory.PermissionWriteDocument,
			authz.SessionRef{Namespace: "default", Name: "s1"}),
	}, nil
}

// realDocumentClient serves a real memory handler over an in-memory backend and
// returns a client holding the bearer of the session documentSession runs as.
func realDocumentClient(t *testing.T) *httpclient.Client {
	t.Helper()
	reg := tokens.NewRegistry()
	reg.Set(memory.NamespacedName{Namespace: "default", Name: "s1"}, "tok-s1", "")
	srv := httptest.NewServer(httpsrv.NewHandler(memory.NewLocal(meminmem.NewBackend()), reg,
		httpsrv.WithPools(documentGrants{})))
	t.Cleanup(srv.Close)
	return httpclient.New(srv.URL, "tok-s1")
}

func TestDocumentToolsAgainstTheRealServer(t *testing.T) {
	c := realDocumentClient(t)
	sess := documentSession(c)

	missing := readDocument(t, sess, `{"resource":"dossier:d-1","name":"lore"}`)
	require.False(t, missing.IsError, missing.Content)
	assert.Contains(t, missing.Content, `"exists":false`)

	first := writeDocument(t, sess, `{"resource":"dossier:d-1","name":"lore","text":"first body","based_on_revision":0,"summary":"start"}`)
	require.False(t, first.IsError, first.Content)
	assert.JSONEq(t, `{"resource":"dossier:d-1","name":"lore","revision":1}`, first.Content)

	second := writeDocument(t, sess, `{"resource":"dossier:d-1","name":"lore","text":"SECRET second body","based_on_revision":1,"summary":"more"}`)
	require.False(t, second.IsError, second.Content)

	got := readDocument(t, sess, `{"resource":"dossier:d-1","name":"lore"}`)
	require.False(t, got.IsError, got.Content)
	var doc struct {
		Revision int    `json:"revision"`
		Summary  string `json:"summary"`
		Text     string `json:"text"`
	}
	require.NoError(t, json.Unmarshal([]byte(got.Content), &doc))
	assert.Equal(t, 2, doc.Revision)
	assert.Equal(t, "more", doc.Summary)
	assert.Equal(t, "SECRET second body", doc.Text)

	list := listDocuments(t, sess, `{"resource":"dossier:d-1"}`)
	require.False(t, list.IsError, list.Content)
	assert.Contains(t, list.Content, `"name":"lore","revision":2`)

	// The stored author is the session's: the server accepted it because its
	// session half matches the bearer.
	e, found, err := c.GetDocument(context.Background(),
		memory.Scope{Kind: "session", ID: "default/s1"}, memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:d-1"}, "lore", 2)
	require.NoError(t, err)
	require.True(t, found)
	stored, err := documentrevision.Decode(e)
	require.NoError(t, err)
	assert.Equal(t, documentrevision.Author{Session: "default/s1", AgentClass: "learner", Subject: "user:a@b.c"}, stored.Author)
}

func TestWriteDocumentRecognisesTheRealServersConflicts(t *testing.T) {
	const moved = `write_document: "lore" on dossier:d-1 has moved on since the revision this write was based on. Read it again and base your change on the revision it returns.`
	cases := map[string]string{
		// Someone else already wrote revision 2: a bare 409.
		"stale": `{"resource":"dossier:d-1","name":"lore","text":"mine","based_on_revision":1,"summary":"mine"}`,
		// Revision 4 with only 1 and 2 present: 409 with the gap sentinel.
		"gap": `{"resource":"dossier:d-1","name":"lore","text":"mine","based_on_revision":3,"summary":"mine"}`,
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			sess := documentSession(realDocumentClient(t))
			for _, setup := range []string{
				`{"resource":"dossier:d-1","name":"lore","text":"first","based_on_revision":0,"summary":"s"}`,
				`{"resource":"dossier:d-1","name":"lore","text":"SECRET theirs","based_on_revision":1,"summary":"s"}`,
			} {
				res := writeDocument(t, sess, setup)
				require.False(t, res.IsError, res.Content)
			}

			res := writeDocument(t, sess, args)

			assert.True(t, res.IsError)
			assert.Equal(t, moved, res.Content)
			assert.False(t, strings.Contains(res.Content, "SECRET"), "a refusal must never carry document text")
		})
	}
}
