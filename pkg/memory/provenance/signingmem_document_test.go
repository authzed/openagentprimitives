// pkg/memory/provenance/signingmem_document_test.go — SigningMemory's
// forwarding of document reads.
//
// SigningMemory embeds memory.Memory as an interface field, so the concrete
// inner's DocumentReader methods are not promoted on their own: the wrapper
// has to forward them, and say which inner it holds when it cannot.
package provenance_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/httpsrv"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/pools"
	"github.com/authzed/openagentprimitives/pkg/memory/provenance"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
)

// recordingDocReader is a memory.Memory that also reads documents, recording
// what it was asked.
type recordingDocReader struct {
	memory.Memory
	gotSession, gotPool memory.Scope
	gotName             string
	gotRevision         int
	entry               memory.Entry
	summaries           []memory.DocumentSummary
}

func (r *recordingDocReader) GetDocument(_ context.Context, sessionScope, poolScope memory.Scope, name string, revision int) (memory.Entry, bool, error) {
	r.gotSession, r.gotPool, r.gotName, r.gotRevision = sessionScope, poolScope, name, revision
	return r.entry, true, nil
}

func (r *recordingDocReader) ListDocuments(_ context.Context, sessionScope, poolScope memory.Scope) ([]memory.DocumentSummary, error) {
	r.gotSession, r.gotPool = sessionScope, poolScope
	return r.summaries, nil
}

func TestSigningMemory_DocumentReadsForwardToTheInner(t *testing.T) {
	sess := memory.Scope{Kind: "session", ID: "ns/sess"}
	pool, err := memory.ResourceScope("dossier", "d-1")
	require.NoError(t, err)
	inner := &recordingDocReader{
		Memory:    memory.NewLocal(inmem.NewBackend()),
		entry:     memory.Entry{ID: documentrevision.EntryID("lore", 2)},
		summaries: []memory.DocumentSummary{{Name: "lore", Revision: 2}},
	}
	signed := provenance.NewSigningMemory(inner, provenance.NewSigner(testKey(31), "system:runner"))

	e, found, err := signed.GetDocument(context.Background(), sess, pool, "lore", 2)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, inner.entry, e)
	assert.Equal(t, sess, inner.gotSession)
	assert.Equal(t, pool, inner.gotPool)
	assert.Equal(t, "lore", inner.gotName)
	assert.Equal(t, 2, inner.gotRevision)

	inner.gotSession, inner.gotPool = memory.Scope{}, memory.Scope{}
	list, err := signed.ListDocuments(context.Background(), sess, pool)
	require.NoError(t, err)
	assert.Equal(t, inner.summaries, list)
	assert.Equal(t, sess, inner.gotSession)
	assert.Equal(t, pool, inner.gotPool)
}

func TestSigningMemory_DocumentReadsFailLoudlyWhenTheInnerCannotReadDocuments(t *testing.T) {
	sess := memory.Scope{Kind: "session", ID: "ns/sess"}
	pool, err := memory.ResourceScope("dossier", "d-1")
	require.NoError(t, err)
	signed := provenance.NewSigningMemory(memory.NewLocal(inmem.NewBackend()), provenance.NewSigner(testKey(32), "system:runner"))

	_, found, err := signed.GetDocument(context.Background(), sess, pool, "lore", 0)
	require.Error(t, err)
	assert.False(t, found)
	assert.Contains(t, err.Error(), "does not implement memory.DocumentReader")
	assert.Contains(t, err.Error(), "memory.Local", "names the concrete inner type")

	_, err = signed.ListDocuments(context.Background(), sess, pool)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not implement memory.DocumentReader")
	assert.Contains(t, err.Error(), "memory.Local", "names the concrete inner type")
}

// readSlot is a pools.RelationshipReader giving the session under test a
// read-only slot on each listed resource.
type readSlot []string

func (s readSlot) ReadRelationships(_ context.Context, _ pools.RelFilter) ([]authz.Relation, error) {
	sess := authz.SessionRef{Namespace: poolTestNS, Name: poolTestSess}
	var rels []authz.Relation
	for _, ref := range s {
		objType, objID, _ := strings.Cut(ref, ":")
		rels = append(rels, authz.SlotGrantRelation(objType, objID, "read", sess))
	}
	return rels, nil
}

// The composition the runner holds — SigningMemory over an httpclient.Client —
// reads a document through the real server.
func TestSigningMemory_DocumentReadsReachTheRealMemoryAPI(t *testing.T) {
	// Other tests in this package empty the Kind registry; register the real
	// Kind for this one, as registerObservationKind does for observations.
	memory.ResetRegistryForTest()
	memory.RegisterKind(documentrevision.Kind{})
	t.Cleanup(memory.ResetRegistryForTest)

	pool, err := memory.ResourceScope("dossier", "d-1")
	require.NoError(t, err)
	local := memory.NewLocal(inmem.NewBackend())
	for rev := 1; rev <= 2; rev++ {
		e, err := documentrevision.NewEntry(documentrevision.Content{
			Name: "lore", Revision: rev, Text: "lore text", Author: documentrevision.Author{Session: poolTestNS + "/" + poolTestSess},
		})
		require.NoError(t, err)
		e.Scope = pool
		_, err = local.Put(memory.SystemContext(context.Background(), "test-seed"), e)
		require.NoError(t, err)
	}
	reg := tokens.NewRegistry()
	reg.Set(memory.NamespacedName{Namespace: poolTestNS, Name: poolTestSess}, poolTestTok, "")
	srv := httptest.NewServer(httpsrv.NewHandler(local, reg, httpsrv.WithPools(readSlot{"dossier:d-1"})))
	t.Cleanup(srv.Close)
	signed := provenance.NewSigningMemory(httpclient.New(srv.URL, poolTestTok), provenance.NewSigner(testKey(33), "system:runner"))
	sess := memory.Scope{Kind: "session", ID: poolTestNS + "/" + poolTestSess}

	e, found, err := signed.GetDocument(context.Background(), sess, pool, "lore", 0)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, documentrevision.EntryID("lore", 2), e.ID)

	_, found, err = signed.GetDocument(context.Background(), sess, pool, "notes", 0)
	require.NoError(t, err)
	assert.False(t, found)

	list, err := signed.ListDocuments(context.Background(), sess, pool)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "lore", list[0].Name)
	assert.Equal(t, 2, list[0].Revision)
	assert.WithinDuration(t, time.Now(), list[0].CreatedAt, time.Minute)
}
