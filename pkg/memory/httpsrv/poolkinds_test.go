// pkg/memory/httpsrv/poolkinds_test.go — which kinds may be written into a
// resource pool, and under which grant.
//
// A resource has two write grants, write_memory and write_document, and each
// authorizes writing one kind into its pool and nothing else. These tests pin
// that a POST is proved against the grant for ITS kind, that a kind outside
// the table cannot be written into a pool under any grant, and that a GET
// naming a pool still needs some write grant but not a particular one.
//
// Same white-box harness as httpsrv_poolwrite_test.go.
package httpsrv

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/label"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/observation"
)

// tokenSessionRef is the Author.Session a revision written by the test token
// must carry.
const tokenSessionRef = poolWriteNS + "/" + poolWriteSess

// revisionEntry builds a document_revision Entry the way every real writer
// does (documentrevision.NewEntry), authored by the test token's session.
func revisionEntry(t *testing.T, name string, revision int, text string) memory.Entry {
	t.Helper()
	e, err := documentrevision.NewEntry(documentrevision.Content{
		Name:     name,
		Revision: revision,
		Text:     text,
		Summary:  "revision " + text,
		Author:   documentrevision.Author{Session: tokenSessionRef, AgentClass: "default/dossier", Subject: "user:alice"},
	})
	require.NoError(t, err, "build revision entry")
	return e
}

// A kind outside the table is refused on POST into a pool even when the
// session holds write_memory there: the grant authorizes observations, not
// every kind.
func TestPoolRefusesAKindOutsideTheTable(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{writeGrants: []string{"dossier:d-1"}})

	code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, label.KindName, "?pool=dossier:d-1",
		memory.Entry{Content: []byte(`{}`)})

	assert.Equal(t, http.StatusForbidden, code)
	assert.Contains(t, body, `kind "label" may not be written into a resource pool`)
	assert.Empty(t, listScope(t, h, poolWriteNS, poolWriteSess, label.KindName),
		"a refused pool write must not fall back to the session scope")
}

// write_memory authorizes observations; write_document does not.
func TestObservationNeedsWriteMemory(t *testing.T) {
	obs := memory.Entry{Content: mustJSON(t, observation.Content{Text: "prefers async review"})}

	t.Run("write_document only: 403", func(t *testing.T) {
		h := newHandlerWithPools(t, stubPools{writeDocumentGrants: []string{"dossier:d-1"}})
		code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, observation.KindName, "?pool=dossier:d-1", obs)
		assert.Equal(t, http.StatusForbidden, code, "a document write grant must not authorize an observation")
		assert.Contains(t, body, "dossier:d-1")
		assert.Empty(t, listScope(t, h, poolWriteNS, poolWriteSess, observation.KindName))
	})

	t.Run("write_memory: 201 into the pool", func(t *testing.T) {
		h := newHandlerWithPools(t, stubPools{writeGrants: []string{"dossier:d-1"}})
		got := postEntry(t, h, poolWriteNS, poolWriteSess, observation.KindName, "?pool=dossier:d-1", obs)
		assert.Equal(t, memory.Scope{Kind: "resource", ID: "dossier:d-1"}, got.Scope)
	})
}

// write_document authorizes document revisions; write_memory does not.
func TestDocumentRevisionNeedsWriteDocument(t *testing.T) {
	t.Run("write_memory only: 403", func(t *testing.T) {
		h := newHandlerWithPools(t, stubPools{writeGrants: []string{"dossier:d-1"}})
		code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, "?pool=dossier:d-1",
			revisionEntry(t, "lore", 1, "first"))
		assert.Equal(t, http.StatusForbidden, code, "an observation write grant must not authorize a document revision")
		assert.Contains(t, body, "dossier:d-1")
		assert.NotContains(t, body, "first", "a refusal must never carry document text")
	})

	t.Run("write_document: 201 into the pool", func(t *testing.T) {
		h := newHandlerWithPools(t, stubPools{writeDocumentGrants: []string{"dossier:d-1"}})
		want := revisionEntry(t, "lore", 1, "first")
		got := postEntry(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, "?pool=dossier:d-1", want)
		assert.Equal(t, memory.Scope{Kind: "resource", ID: "dossier:d-1"}, got.Scope)
		assert.Equal(t, want.ID, got.ID)
	})
}

// A GET naming a pool is a listing, and any write grant proves the pool — so
// a write_document-only session can seed its signing chain from the pool's
// observations (provenance.SigningMemory reads the pool back before its first
// write).
func TestPoolGETAllowedWithEitherWriteGrant(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{writeDocumentGrants: []string{"dossier:d-1"}})

	got := listEntries(t, h, poolWriteNS, poolWriteSess, observation.KindName, "?pool=dossier:d-1")
	assert.Empty(t, got)
}

// A read-only slot still does not prove a pool on the keyed route; the hint
// names the route that does serve it.
func TestPoolGETRefusedWithReadOnlyGrant(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{readGrants: []string{"dossier:d-1"}})

	code, body := getEntriesRaw(t, h, poolWriteNS, poolWriteSess, observation.KindName, "?pool=dossier:d-1")
	assert.Equal(t, http.StatusForbidden, code)
	assert.Contains(t, body, "reachable through _search")
}

// A document lives on a resource, so a revision POSTed to the session scope is
// refused rather than stored somewhere no document reader looks.
func TestDocumentRevisionWithoutPoolIsRefused(t *testing.T) {
	h := newHandlerWithPools(t, stubPools{writeDocumentGrants: []string{"dossier:d-1"}})

	code, body := postEntryRaw(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName, "",
		revisionEntry(t, "lore", 1, "first"))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, body, "?pool=")
	assert.Empty(t, listScope(t, h, poolWriteNS, poolWriteSess, documentrevision.KindName),
		"nothing may land in the session scope")
}
