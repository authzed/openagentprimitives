// pkg/memory/provenance/signingmem_document_test.go — SigningMemory's
// forwarding of document reads.
//
// SigningMemory embeds memory.Memory as an interface field, so the concrete
// inner's DocumentReader methods are not promoted on their own: the wrapper
// has to forward them, and say which inner it holds when it cannot.
package provenance_test

import (
	"context"
	"errors"
	"net/http"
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

// docWriteSlots gives each listed session a write_document slot on every
// listed resource, answering only for the session the filter names.
type docWriteSlots struct {
	sessions  []string // "<ns>/<name>"
	resources []string
}

func (s docWriteSlots) ReadRelationships(_ context.Context, f pools.RelFilter) ([]authz.Relation, error) {
	var rels []authz.Relation
	for _, sess := range s.sessions {
		if f.SubjectID != "" && f.SubjectID != sess {
			continue
		}
		ns, name, _ := strings.Cut(sess, "/")
		for _, ref := range s.resources {
			objType, objID, _ := strings.Cut(ref, ":")
			rels = append(rels, authz.SlotGrantRelation(objType, objID, memory.PermissionWriteDocument,
				authz.SessionRef{Namespace: ns, Name: name}))
		}
	}
	return rels, nil
}

// countingClient is the runner's memory client with its pool reads counted:
// every chain seed into a pool goes through QueryPool, so the count and the
// content bytes are exactly what seeding cost.
type countingClient struct {
	*httpclient.Client
	queries      int
	contentBytes int
	// failPuts, when set, fails the next pool write without sending it, the
	// way a dropped connection does: an error with no response to say whether
	// the write landed.
	failPuts error
}

func (c *countingClient) QueryPool(ctx context.Context, sessionScope, poolScope memory.Scope, q memory.Query) (memory.QueryResult, error) {
	res, err := c.Client.QueryPool(ctx, sessionScope, poolScope, q)
	c.queries++
	for _, e := range res.Entries {
		c.contentBytes += len(e.Content)
	}
	return res, err
}

func (c *countingClient) PutToPool(ctx context.Context, sessionScope, poolScope memory.Scope, e memory.Entry) (memory.Entry, error) {
	if err := c.failPuts; err != nil {
		c.failPuts = nil
		return memory.Entry{}, err
	}
	return c.Client.PutToPool(ctx, sessionScope, poolScope, e)
}

func (c *countingClient) reset() { c.queries, c.contentBytes = 0, 0 }

// docWriter is one session writing documents through the production
// composition: a SigningMemory over the session's own client.
type docWriter struct {
	session memory.Scope
	signer  *provenance.Signer
	client  *countingClient
	mem     *provenance.SigningMemory
}

func (w *docWriter) write(t *testing.T, pool memory.Scope, name string, revision int, text string) (memory.Entry, error) {
	t.Helper()
	e, err := documentrevision.NewEntry(documentrevision.Content{
		Name: name, Revision: revision, Text: text, Summary: "s",
		Author: documentrevision.Author{Session: w.session.ID, AgentClass: "default/dossier", Subject: "user:alice"},
	})
	require.NoError(t, err)
	return w.mem.PutToPool(context.Background(), w.session, pool, e)
}

// documentWriters stands up the real memory API with verify-on-write and two
// sessions, each holding a write_document slot on dossier:d-1, and returns a
// writer for each, the facade, and the keys that verify both chains.
func documentWriters(t *testing.T) (a, b *docWriter, local *memory.Local, keys provenance.MapKeyLookup) {
	t.Helper()
	memory.ResetRegistryForTest()
	memory.RegisterKind(documentrevision.Kind{})
	t.Cleanup(memory.ResetRegistryForTest)

	keys = provenance.MapKeyLookup{}
	reg := tokens.NewRegistry()
	writers := []*docWriter{}
	for i, name := range []string{"sess-a", "sess-b"} {
		priv := testKey(byte(41 + i))
		signer := provenance.NewSigner(priv, provenance.SessionPublisher(poolTestNS, name))
		keys[provenance.PubKeyRef{Publisher: signer.Publisher(), KeyID: signer.KeyID()}] = pub(priv)
		reg.Set(memory.NamespacedName{Namespace: poolTestNS, Name: name}, "tok-"+name, "")
		writers = append(writers, &docWriter{session: memory.Scope{Kind: "session", ID: poolTestNS + "/" + name}, signer: signer})
	}
	local = memory.NewLocal(inmem.NewBackend(), memory.WithProvenanceVerifier(provenance.NewWriteVerifier(keys)))
	srv := httptest.NewServer(httpsrv.NewHandler(local, reg, httpsrv.WithPools(docWriteSlots{
		sessions:  []string{poolTestNS + "/sess-a", poolTestNS + "/sess-b"},
		resources: []string{"dossier:d-1"},
	})))
	t.Cleanup(srv.Close)
	for _, w := range writers {
		_, name, _ := strings.Cut(w.session.ID, "/")
		w.client = &countingClient{Client: httpclient.New(srv.URL, "tok-"+name)}
		w.mem = provenance.NewSigningMemory(w.client, w.signer)
	}
	return writers[0], writers[1], local, keys
}

// chainOf returns publisher's entries in pool, in chain order.
func chainOf(t *testing.T, local *memory.Local, pool memory.Scope, publisher string) []memory.Entry {
	t.Helper()
	res, err := local.Query(memory.WithSystemApproval(context.Background(), "test"),
		memory.Query{Scope: pool, Kinds: []string{documentrevision.KindName}})
	require.NoError(t, err)
	var mine []memory.Entry
	for _, e := range res.Entries {
		if e.Provenance != nil && e.Provenance.Publisher == publisher {
			mine = append(mine, e)
		}
	}
	return entriesBySeq(t, mine)
}

// The loser of a race on a document gets a 409 and retries. Neither the
// refusal nor the retry may re-read the pool: the server stored nothing, so
// the chain head is restored in place and the retry signs from it. Before,
// every failed write discarded the head, and the retry downloaded every
// revision in the pool, text included, to rebuild it.
func TestSigningMemory_PutToPool_A409RetryDoesNotRereadThePool(t *testing.T) {
	a, b, local, keys := documentWriters(t)
	pool, err := memory.ResourceScope("dossier", "d-1")
	require.NoError(t, err)
	big := strings.Repeat("x", 200<<10)

	for rev := 1; rev <= 3; rev++ {
		_, err := a.write(t, pool, "lore", rev, big)
		require.NoError(t, err)
	}

	// b's first write into the pool seeds its chain: one read of the pool,
	// which is the cost the docs accept.
	_, err = b.write(t, pool, "notes", 1, "b's own notes")
	require.NoError(t, err)
	require.Positive(t, b.client.queries, "fixture: the first write seeds by reading the pool")
	require.Greater(t, b.client.contentBytes, 3*len(big), "fixture: the seed read every revision")

	// b read lore at revision 2 and a has since written revision 3.
	b.client.reset()
	_, err = b.write(t, pool, "lore", 3, "b's rework of revision 2")
	require.Error(t, err)
	status, ok := httpclient.StatusCode(err)
	require.True(t, ok, "err=%v", err)
	require.Equal(t, http.StatusConflict, status)
	assert.Zero(t, b.client.queries, "a refused write reads nothing")

	// The retry, on top of the revision b now knows about.
	stored, err := b.write(t, pool, "lore", 4, "b's rework of revision 3")
	require.NoError(t, err)
	assert.Zero(t, b.client.queries, "the retry signs from the restored head: no re-seed")
	assert.Zero(t, b.client.contentBytes)
	require.NotNil(t, stored.Provenance)
	assert.Equal(t, uint64(2), stored.Provenance.Seq, "the refused write did not use up a position")

	// A write that skips ahead is the other 409 (ErrDocumentRevisionGap); it
	// is undone the same way.
	_, err = b.write(t, pool, "lore", 9, "ahead of itself")
	require.ErrorIs(t, err, documentrevision.ErrDocumentRevisionGap)
	_, err = b.write(t, pool, "notes", 2, "more notes")
	require.NoError(t, err)
	assert.Zero(t, b.client.queries)

	for _, w := range []*docWriter{a, b} {
		chain := chainOf(t, local, pool, w.signer.Publisher())
		report := provenance.NewVerifier(keys).VerifyChain(w.signer.Publisher(), chain, nil)
		assert.Empty(t, report.Findings, "%s's chain must be gap-free and fork-free", w.signer.Publisher())
	}
	assert.Len(t, chainOf(t, local, pool, b.signer.Publisher()), 3, "notes 1, lore 4, notes 2")
}

// A failure that says nothing about whether the write landed still discards
// the head and re-reads the pool: rewinding there could sign the next entry
// over a position that was in fact stored.
func TestSigningMemory_PutToPool_AnUnknownOutcomeStillReseeds(t *testing.T) {
	_, b, local, keys := documentWriters(t)
	pool, err := memory.ResourceScope("dossier", "d-1")
	require.NoError(t, err)

	_, err = b.write(t, pool, "lore", 1, "first")
	require.NoError(t, err)

	b.client.reset()
	b.client.failPuts = errors.New("read tcp: connection reset by peer")
	_, err = b.write(t, pool, "lore", 2, "second")
	require.Error(t, err)
	_, err = b.write(t, pool, "lore", 2, "second")
	require.NoError(t, err)
	assert.Positive(t, b.client.queries, "the write after an unknown outcome re-derives the head from the pool")

	chain := chainOf(t, local, pool, b.signer.Publisher())
	require.Len(t, chain, 2)
	assert.Empty(t, provenance.NewVerifier(keys).VerifyChain(b.signer.Publisher(), chain, nil).Findings)
}
