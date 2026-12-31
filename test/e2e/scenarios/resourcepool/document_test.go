//go:build e2e

// This file proves resource DOCUMENTS end to end: a named, revisable text kept
// on a resource as append-only document_revision entries, written under a
// write_document slot grant and read under any slot grant.
//
// It is a scenario against the real handler for the reason pool_write_test.go
// gives: the e2e in-process harness wires the runner's memory to a plain
// *memory.Local, which implements neither memory.PoolWriter nor
// memory.DocumentReader, so the document tools inside the harness refuse every
// call for want of a backend. Everything under test here lives in
// pkg/memory/httpsrv — destinationFor and its per-kind table on the write,
// validateDocumentWrite's author and revision checks, readPoolFor on the two
// document routes — so the handler is built the way
// internal/cmd/operator/main.go builds one, over the harness's real SpiceDB,
// and driven by the production client with a per-session bearer, exactly as a
// runner drives it. Grants are seeded with grantSlot (pool_read_test.go) on the
// relations the fixture's three AgentClasses compose.
//
// Writes that are EXPECTED to land go through provenance.SigningMemory over
// httpclient.Client, the stack internal/cmd/runner/main.go builds. Writes that
// are expected to be REFUSED go through the bare httpclient.Client, unsigned.
// That is deliberate, not a shortcut: SigningMemory reads the pool back to seed
// its chain before its first write, and that read needs a write grant, so for
// a session holding none the refusal would come from the seed and the POST
// under test would never be sent. And the harness's facade verifies no
// signatures, so an unsigned entry the door let through WOULD be stored — the
// door is the only thing that can refuse it.
package resourcepool_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	spicedbv1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/hooks"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/httpsrv"
	memoryinmem "github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/infoleakagetaint"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/label"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/observation"
	"github.com/authzed/openagentprimitives/pkg/memory/provenance"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
	"github.com/authzed/openagentprimitives/test/e2e"
)

const (
	// docFixtureClass is the fixture's THIRD AgentClass. It exists only to
	// declare `dossier/write_document`, so the composed schema carries
	// slot_grant_write_document; see 03-agent.yaml.
	docFixtureClass = "dossier-doc-write-e2e"

	// docSlotPermission is the one slot that puts a resource in a session's
	// WriteDocument pools. Not write_memory: that admits observations only.
	docSlotPermission = memory.PermissionWriteDocument

	// docName is the document every scenario revises. The fixture's pool
	// holds nothing else unless a scenario says so.
	docName = "lore"

	// docRequester is the subject recorded as a revision's requester. The
	// server checks only Author.Session, which it binds to the token.
	docRequester = "user:document-e2e-requester@example.com"
)

// TestE2E_Document_WriteReadList is the positive path: a write_document grant
// lets a session write revisions into the resource's pool, and they read back
// by name, by revision, and in a listing.
func TestE2E_Document_WriteReadList(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-write-read-list")
	writer := env.session(t, "doc-wrl-writer")
	env.grant(t, pool, docSlotPermission, writer)
	stranger := env.session(t, "doc-wrl-stranger")

	ctx := context.Background()
	writer.writeOK(t, pool, docName, 1, "lore revision one", "first draft")
	writer.writeOK(t, pool, docName, 2, "lore revision two", "second draft")
	writer.writeOK(t, pool, "rules", 1, "rules revision one", "")

	t.Run("the latest revision reads back with its author, at the pool's scope", func(t *testing.T) {
		got := writer.latest(t, pool, docName)
		assert.Equal(t, 2, got.Revision)
		assert.Equal(t, "lore revision two", got.Text)
		assert.Equal(t, "second draft", got.Summary)
		assert.Equal(t, writer.sessionID(), got.Author.Session,
			"the author is the session that wrote it")

		e, found, err := writer.client.GetDocument(ctx, writer.own, pool, docName, 0)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, pool, e.Scope, "a document lives in the resource's pool, not the writer's own scope")
		assert.Equal(t, documentrevision.EntryID(docName, 2), e.ID)
	})

	t.Run("an earlier revision is still there, unchanged", func(t *testing.T) {
		got := writer.revision(t, pool, docName, 1)
		assert.Equal(t, "lore revision one", got.Text)
		assert.Equal(t, "first draft", got.Summary)
	})

	t.Run("a document or revision the pool does not hold reads as not found", func(t *testing.T) {
		_, found, err := writer.client.GetDocument(ctx, writer.own, pool, "never-written", 0)
		require.NoError(t, err, "a missing document is an answer, not an error")
		assert.False(t, found)
		_, found, err = writer.client.GetDocument(ctx, writer.own, pool, docName, 3)
		require.NoError(t, err)
		assert.False(t, found, "revision 3 was never written")
	})

	t.Run("the listing names each document once, at its latest revision", func(t *testing.T) {
		assert.Equal(t, []nameRev{{docName, 2}, {"rules", 1}}, writer.list(t, pool))
	})

	t.Run("a document is written into a pool: a POST with no ?pool= is refused", func(t *testing.T) {
		e := writer.entry(t, docName, 3, "lore written to the session scope")
		_, err := writer.client.Put(ctx, withScope(e, writer.own))
		assertStatus(t, err, http.StatusBadRequest)
		assert.Contains(t, err.Error(), "?pool=", "the refusal must say where a document goes")
		assert.Equal(t, 2, writer.latest(t, pool, docName).Revision, "nothing landed in the pool either")
	})

	t.Run("no slot, no read: a session with no grant on the resource reads nothing", func(t *testing.T) {
		_, _, err := stranger.client.GetDocument(ctx, stranger.own, pool, docName, 0)
		assertStatus(t, err, http.StatusForbidden)
		_, err = stranger.client.ListDocuments(ctx, stranger.own, pool)
		assertStatus(t, err, http.StatusForbidden)
	})
}

// TestE2E_Document_StaleWriterIsRefusedThenSucceedsAfterRereading is the
// concurrency contract: two sessions may both revise a document, and the one
// that wrote from an older revision is told so rather than overwriting the
// other. It reads again and its next write lands on top.
func TestE2E_Document_StaleWriterIsRefusedThenSucceedsAfterRereading(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-stale")
	alice := env.session(t, "doc-stale-alice")
	bob := env.session(t, "doc-stale-bob")
	env.grant(t, pool, docSlotPermission, alice)
	env.grant(t, pool, docSlotPermission, bob)

	alice.writeOK(t, pool, docName, 1, "alice's first text", "")
	bobSaw := bob.latest(t, pool, docName)
	require.Equal(t, 1, bobSaw.Revision, "precondition: bob read revision 1")

	alice.writeOK(t, pool, docName, 2, "alice's second text", "")

	// Bob writes the revision after the one he read, which alice has since
	// taken.
	_, err := bob.write(t, pool, docName, bobSaw.Revision+1, "bob's text based on revision 1", "")
	assertStatus(t, err, http.StatusConflict)
	assert.False(t, errors.Is(err, documentrevision.ErrDocumentRevisionGap),
		"a stale write is not a gap: the revision before it exists; got %v", err)

	got := bob.latest(t, pool, docName)
	assert.Equal(t, 2, got.Revision)
	assert.Equal(t, "alice's second text", got.Text, "the refused write must not replace alice's revision")
	assert.Equal(t, alice.sessionID(), got.Author.Session)

	// Bob reads again and writes on top of what he now sees.
	reread := bob.latest(t, pool, docName)
	bob.writeOK(t, pool, docName, reread.Revision+1, "bob's text based on revision 2", "")

	got = bob.latest(t, pool, docName)
	assert.Equal(t, 3, got.Revision)
	assert.Equal(t, "bob's text based on revision 2", got.Text)
	assert.Equal(t, bob.sessionID(), got.Author.Session)
	assert.Equal(t, "alice's second text", bob.revision(t, pool, docName, 2).Text,
		"revision 2 is still alice's")
}

// TestE2E_Document_WriterAheadOfLatestIsRefused: a revision is the one after
// the latest or it is refused. A skipped number would hide every revision
// after it from a reader that finds the latest by counting up.
func TestE2E_Document_WriterAheadOfLatestIsRefused(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-ahead")
	writer := env.session(t, "doc-ahead-writer")
	env.grant(t, pool, docSlotPermission, writer)
	ctx := context.Background()

	t.Run("a new document must start at revision 1", func(t *testing.T) {
		_, err := writer.write(t, pool, "fresh", 2, "skips revision 1", "")
		assertStatus(t, err, http.StatusConflict)
		assert.True(t, errors.Is(err, documentrevision.ErrDocumentRevisionGap),
			"the client must rebuild the gap sentinel; got %v", err)
		_, found, err := writer.client.GetDocument(ctx, writer.own, pool, "fresh", 0)
		require.NoError(t, err)
		assert.False(t, found, "the refused revision must not have created the document")
	})

	t.Run("an existing document refuses a revision past the next one", func(t *testing.T) {
		writer.writeOK(t, pool, docName, 1, "revision one", "")

		_, err := writer.write(t, pool, docName, 3, "skips revision 2", "")
		assertStatus(t, err, http.StatusConflict)
		assert.True(t, errors.Is(err, documentrevision.ErrDocumentRevisionGap),
			"the client must rebuild the gap sentinel; got %v", err)

		assert.Equal(t, 1, writer.latest(t, pool, docName).Revision)
		_, found, err := writer.client.GetDocument(ctx, writer.own, pool, docName, 3)
		require.NoError(t, err)
		assert.False(t, found, "revision 3 must not have been stored")

		// The refusal was about the number, not about the writer: the next
		// revision lands.
		writer.writeOK(t, pool, docName, 2, "revision two", "")
		assert.Equal(t, 2, writer.latest(t, pool, docName).Revision)
	})
}

// TestE2E_Document_ReadSlotCannotWrite: any slot grant reads a resource's
// documents, and only write_document revises them. The reader is shown to
// reach the document first, so the refusal is about direction, not reach.
func TestE2E_Document_ReadSlotCannotWrite(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-read-slot")
	writer := env.session(t, "doc-readslot-writer")
	reader := env.session(t, "doc-readslot-reader")
	env.grant(t, pool, docSlotPermission, writer)
	env.grant(t, pool, slotPermission, reader)

	writer.writeOK(t, pool, docName, 1, "written by the writer", "")

	got := reader.latest(t, pool, docName)
	require.Equal(t, "written by the writer", got.Text,
		"precondition: a slot_grant_%s must let the reader read the document", slotPermission)
	require.Equal(t, []nameRev{{docName, 1}}, reader.list(t, pool),
		"precondition: and list it")

	_, err := reader.client.PutToPool(context.Background(), reader.own, pool,
		reader.entry(t, docName, 2, "the reader's attempted revision"))
	assertStatus(t, err, http.StatusForbidden)
	assert.Contains(t, err.Error(), pool.ID, "the refusal must name the destination it refused")

	got = reader.latest(t, pool, docName)
	assert.Equal(t, 1, got.Revision, "the refused revision must not have landed")
	assert.Equal(t, writer.sessionID(), got.Author.Session)
}

// TestE2E_Document_WriteMemoryCannotWriteADocument: write_memory admits an
// observation into the pool and nothing else. The same session is shown to
// write an observation first, so the refusal is about the kind, not the grant.
func TestE2E_Document_WriteMemoryCannotWriteADocument(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-write-memory")
	noter := env.session(t, "doc-writememory-noter")
	env.grant(t, pool, writeSlotPermission, noter)
	ctx := context.Background()

	obs, err := observation.NewEntry("an observation the write_memory grant lets in", nil)
	require.NoError(t, err)
	_, err = noter.signed.PutToPool(ctx, noter.own, pool, obs)
	require.NoError(t, err, "precondition: slot_grant_%s must admit an observation", writeSlotPermission)

	_, err = noter.client.PutToPool(ctx, noter.own, pool,
		noter.entry(t, docName, 1, "a document the write_memory grant must not let in"))
	assertStatus(t, err, http.StatusForbidden)
	assert.Contains(t, err.Error(), pool.ID, "the refusal must name the destination it refused")

	// The session can READ the pool's documents (any slot does), which is how
	// it is shown that nothing landed.
	_, found, err := noter.client.GetDocument(ctx, noter.own, pool, docName, 0)
	require.NoError(t, err)
	assert.False(t, found, "the refused document must not exist")
	assert.Empty(t, noter.list(t, pool))
}

// TestE2E_Document_WriteDocumentCannotAppendAnObservation: the other
// direction. write_document admits a document revision and no observation, so
// a session cleared to revise a document cannot speak to the pool's
// view_memory audience.
func TestE2E_Document_WriteDocumentCannotAppendAnObservation(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-write-document")
	editor := env.session(t, "doc-writedocument-editor")
	env.grant(t, pool, docSlotPermission, editor)
	ctx := context.Background()

	const anchor = "doc-writedocument-anchor-observation-already-in-the-pool"
	const refused = "doc-writedocument-observation-a-write_document-grant-must-not-let-in"
	seedObservation(t, env.h, pool, "obs-doc-writedocument-anchor", anchor)

	editor.writeOK(t, pool, docName, 1, "a revision the write_document grant lets in", "")

	obs, err := observation.NewEntry(refused, nil)
	require.NoError(t, err)
	_, err = editor.client.PutToPool(ctx, editor.own, pool, obs)
	assertStatus(t, err, http.StatusForbidden)
	assert.Contains(t, err.Error(), pool.ID, "the refusal must name the destination it refused")

	got := searchOK(t, env.srv, editor.token, editor.ns, editor.name, memory.SearchRequest{
		Kinds: []string{observation.KindName},
		Limit: 50,
	})
	require.Contains(t, got.texts, anchor,
		"the pool must still answer the editor's search — otherwise the absence below proves nothing")
	assert.NotContains(t, got.texts, refused, "the refused observation must not be in the pool")
}

// TestE2E_Document_MutableKindIntoAPoolIsRefused: only the kinds in the
// server's pool table may be posted to ?pool=, whatever the session holds. A
// mutable kind is the case that matters: its entry has an ID the writer
// chooses, so admitting one would let a session silently overwrite another's.
func TestE2E_Document_MutableKindIntoAPoolIsRefused(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-mutable")
	holder := env.session(t, "doc-mutable-holder")
	// Both write grants, so no grant is missing for the refusal to be about.
	env.grant(t, pool, writeSlotPermission, holder)
	env.grant(t, pool, docSlotPermission, holder)
	ctx := context.Background()

	// Another writer's label, already in the pool. Seeded through the facade
	// as the platform, because no route lets a session put it there.
	const labelID = "label-dossier-d-doc-mutable"
	seeded := labelEntry(t, pool, labelID, "the label already in the pool")
	_, err := env.h.Memory().Put(memory.SystemContext(ctx, "e2e-seed"), seeded)
	require.NoError(t, err, "seed the pool's label")

	// The session's grants are real: both writes they admit land.
	holder.writeOK(t, pool, docName, 1, "a revision the write_document grant lets in", "")
	obs, err := observation.NewEntry("an observation the write_memory grant lets in", nil)
	require.NoError(t, err)
	_, err = holder.signed.PutToPool(ctx, holder.own, pool, obs)
	require.NoError(t, err, "precondition: slot_grant_%s must admit an observation", writeSlotPermission)

	_, err = holder.client.PutToPool(ctx, holder.own, pool,
		labelEntry(t, pool, labelID, "a label overwriting the one in the pool"))
	assertStatus(t, err, http.StatusForbidden)
	assert.Contains(t, err.Error(), "may not be written into a resource pool",
		"the refusal must be about the kind")

	res, err := env.h.Memory().Query(memory.SystemContext(ctx, "e2e-check"), memory.Query{
		Scope: pool,
		Kinds: []string{label.KindName},
		IDs:   []string{labelID},
	})
	require.NoError(t, err)
	require.Len(t, res.Entries, 1, "the seeded label must still be there")
	var stored label.Label
	require.NoError(t, json.Unmarshal(res.Entries[0].Content, &stored))
	assert.Equal(t, "the label already in the pool", stored.Label, "the refused write must not overwrite it")
}

// TestE2E_Document_SlotOnATypeWithoutViewDocumentIsRefusedAtAdmission: a
// write_document slot on a type that declares no view_document would write
// documents nobody may ever be shown, so the AgentClass controller refuses the
// class. Proved on the fixture's own class: valid while dossier declares
// view_document, refused once the same MCPServer is reapplied without it.
func TestE2E_Document_SlotOnATypeWithoutViewDocumentIsRefusedAtAdmission(t *testing.T) {
	env := startDocumentScenario(t, false)

	// startDocumentScenario has already waited for docFixtureClass to be
	// Valid=True under the fixture as shipped: the positive half, without
	// which a controller that refused every write_document slot would pass.
	env.h.ApplyManifest(strings.ReplaceAll(dossierWithoutViewDocument, "{{MCP_URL}}", env.h.MCP.URL()))
	env.h.WaitForAgentClassInvalid(docFixtureClass, spiceboxv1alpha1.ReasonSlotDeclarationInvalid, 60*time.Second)

	var ac spiceboxv1alpha1.AgentClass
	require.NoError(t, env.h.K8s.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: docFixtureClass}, &ac))
	cond := apimeta.FindStatusCondition(ac.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, memory.PermissionViewDocument,
		"the refusal must name the missing permission")
	assert.Contains(t, cond.Message, poolType, "and the type it is missing from")
}

// TestE2E_Document_RevisionsAreSignedAndVerify: revisions are written signed,
// as a live runner writes them, and what the pool stores carries provenance
// that the platform's verifier accepts. The handler here is built over a
// facade that verifies on write, as the operator's is, so an unsigned revision
// is refused at the door.
func TestE2E_Document_RevisionsAreSignedAndVerify(t *testing.T) {
	env := startDocumentScenario(t, true)
	pool := resourceScope(t, poolType, "d-doc-signed")
	writer := env.session(t, "doc-signed-writer")
	env.grant(t, pool, docSlotPermission, writer)
	ctx := context.Background()

	writer.writeOK(t, pool, docName, 1, "signed revision one", "")
	writer.writeOK(t, pool, docName, 2, "signed revision two", "")

	var stored []memory.Entry
	for rev := 1; rev <= 2; rev++ {
		e, found, err := writer.client.GetDocument(ctx, writer.own, pool, docName, rev)
		require.NoError(t, err)
		require.True(t, found, "revision %d", rev)
		stored = append(stored, e)
	}

	verifier := provenance.NewWriteVerifier(env.reg)
	asWriter := memory.WithTokenSession(ctx, memory.NamespacedName{Namespace: writer.ns, Name: writer.name})
	for _, e := range stored {
		require.NotNil(t, e.Provenance, "revision %s must carry provenance", e.ID)
		assert.Equal(t, writer.publisher(), e.Provenance.Publisher)
		assert.Equal(t, writer.signer.KeyID(), e.Provenance.KeyID)
		assert.NoError(t, verifier.VerifyEntry(asWriter, "", e),
			"the stored revision must pass the verifier the server uses")
	}

	rep := provenance.NewVerifier(env.reg).VerifyChain(writer.publisher(), stored, nil)
	assert.Empty(t, rep.Findings, "the revisions must form an unbroken chain")
	assert.Equal(t, 2, rep.OK)

	t.Run("the verifier is not vacuous: an edited revision fails it", func(t *testing.T) {
		tampered := stored[1]
		c, err := documentrevision.Decode(tampered)
		require.NoError(t, err)
		c.Text = "text nobody signed"
		tampered.Content, err = json.Marshal(c)
		require.NoError(t, err)
		assert.ErrorIs(t, verifier.VerifyEntry(asWriter, "", tampered), memory.ErrBadProvenance)
	})

	t.Run("an unsigned revision is refused at the door", func(t *testing.T) {
		_, err := writer.client.PutToPool(ctx, writer.own, pool, writer.entry(t, docName, 3, "unsigned revision three"))
		assertStatus(t, err, http.StatusForbidden)
		assert.Equal(t, 2, writer.latest(t, pool, docName).Revision, "the unsigned revision must not have landed")
	})
}

// TestE2E_Document_NotReturnedBySearch: a revision is a whole document's text,
// so search never returns one — not by default, and not when asked by name.
// The pool is shown to be searched, so the absence is not an empty search.
func TestE2E_Document_NotReturnedBySearch(t *testing.T) {
	env := startDocumentScenario(t, false)
	pool := resourceScope(t, poolType, "d-doc-search")
	editor := env.session(t, "doc-search-editor")
	env.grant(t, pool, docSlotPermission, editor)
	ctx := context.Background()

	const anchor = "doc-search-anchor-observation-in-the-same-pool"
	const docText = "doc-search-document-text-that-search-must-never-return"
	seedObservation(t, env.h, pool, "obs-doc-search-anchor", anchor)
	editor.writeOK(t, pool, docName, 1, docText, "")
	require.Equal(t, docText, editor.latest(t, pool, docName).Text, "precondition: the document is stored")

	t.Run("a search naming no kinds spans the pool and returns no revision", func(t *testing.T) {
		res, err := editor.client.Search(ctx, memory.SearchRequest{Scopes: []memory.Scope{editor.own}, Limit: 50})
		require.NoError(t, err)

		var sawAnchor bool
		for _, hit := range res.Entries {
			assert.NotEqual(t, documentrevision.KindName, hit.Entry.Kind,
				"search returned document revision %s", hit.Entry.ID)
			assert.NotContains(t, string(hit.Entry.Content), docText)
			if hit.Entry.Scope == pool && strings.Contains(string(hit.Entry.Content), anchor) {
				sawAnchor = true
			}
		}
		assert.True(t, sawAnchor, "the pool's observation must come back — otherwise the absence proves nothing")
	})

	t.Run("a search naming the kind is refused", func(t *testing.T) {
		_, err := editor.client.Search(ctx, memory.SearchRequest{
			Scopes: []memory.Scope{editor.own},
			Kinds:  []string{documentrevision.KindName},
		})
		assert.ErrorIs(t, err, memory.ErrKindNotSearchable)
	})
}

// TestE2E_Document_LeakageGateRefusesAWriteAfterANarrowerRead: a session that
// has read data with a narrow audience may not write it into a document whose
// audience is wider. The session holds write_document on the destination and
// the memory server's door admits the write; the information-leakage gate is
// what refuses it, and it refuses outright, because no approval can widen who
// may read a document.
//
// The gate is the runner's PreToolCall hook (hooks.InfoLeakAudience), asked
// about a write_document call against real SpiceDB tuples, as pool_write_test
// asks it about record_observation. Its declarations are the runner's,
// copied: Loop.memoryPoolWritesDecl and memoryPoolReadsDecl are unexported, so
// the write declaration below is spelled exactly as memoryPoolWritesDecl
// returns it for write_document, and the taint record is the one
// documentResultResources makes info_leak_read append after a read_document.
//
// The fixture gives view_document its own relation (doc_audience) so it can
// differ from view_memory, and each destination is set up so that expanding
// view_memory instead of view_document gives the opposite verdict. The "fixture
// discriminates" subtest proves that, using record_observation's declaration,
// which measures view_memory.
func TestE2E_Document_LeakageGateRefusesAWriteAfterANarrowerRead(t *testing.T) {
	env := startDocumentScenario(t, false)
	ctx := context.Background()

	const (
		source = "d-doc-leak-source" // what the session read
		wider  = "d-doc-leak-wider"  // documents readable by more people than the source
		narrow = "d-doc-leak-narrow" // documents readable by no more than the source

		alice = "doc-leak-alice" // may read the source and every destination
		bob   = "doc-leak-bob"   // may not read the source
	)
	// source: view_document = view_memory = {alice}.
	relate(t, env.h, source, "owner_ref", alice)
	// wider: view_document = {alice, bob}, view_memory = {alice}. A gate
	// expanding view_memory would see no new reader and allow the write.
	relate(t, env.h, wider, "owner_ref", alice)
	relate(t, env.h, wider, "doc_audience", bob)
	// narrow: view_document = {alice}, view_memory = {alice, bob}. A gate
	// expanding view_memory would see bob and refuse the write.
	relate(t, env.h, narrow, "owner_ref", alice)
	relate(t, env.h, narrow, "audience", bob)

	writer := env.session(t, "doc-leak-writer")
	env.grant(t, resourceScope(t, poolType, source), slotPermission, writer)
	env.grant(t, resourceScope(t, poolType, wider), docSlotPermission, writer)
	env.grant(t, resourceScope(t, poolType, narrow), docSlotPermission, writer)

	// What info_leak_read appends after the session's read_document on the
	// source: documentResultResources attributes the result to the resource
	// it names, under view_document.
	taint := []infoleakagetaint.TaintRecord{{
		ToolUseID:    "toolu-doc-leak-read",
		AccessedAt:   time.Now().UTC(),
		ResourceType: poolType,
		ResourceID:   source,
		Permission:   memory.PermissionViewDocument,
		ToolName:     meta.ReadDocumentToolName,
	}}

	// The closure internal/cmd/runner wires as Loop.SpiceDBLookupSubjects; see
	// poolAudience in pr_preference_test.go.
	lookup := func(ctx context.Context, resource, permission string) ([]string, error) {
		return env.h.SpiceDB.LookupSubjects(ctx, resource+"#"+permission)
	}
	asked := 0
	gate := func(writes func(string) *hooks.ToolWritesDecl) *hooks.InfoLeakAudience {
		return hooks.NewInfoLeakAudience(hooks.InfoLeakAudienceDeps{
			Mode:           "enforcing",
			LookupWrites:   writes,
			LookupSubjects: lookup,
			TaintList: func(context.Context) ([]infoleakagetaint.TaintRecord, error) {
				return taint, nil
			},
			// Wired, and counted: a document write must be refused without
			// ever reaching an approver, on a host where one could be asked.
			BuildApprovalAsk: func(context.Context, []string, []infoleakagetaint.TaintRecord, string) (*pipeline.ApprovalAsk, error) {
				asked++
				return &pipeline.ApprovalAsk{}, nil
			},
		})
	}
	// Loop.memoryPoolWritesDecl's answer for each of the two tools.
	documentWrites := func(name string) *hooks.ToolWritesDecl {
		if name != meta.WriteDocumentToolName {
			return nil
		}
		return &hooks.ToolWritesDecl{DestinationArg: "resource", AudiencePermission: memory.PermissionViewDocument}
	}
	observationWrites := func(name string) *hooks.ToolWritesDecl {
		if name != meta.RecordObservationToolName {
			return nil
		}
		return &hooks.ToolWritesDecl{DestinationArg: "resource"}
	}
	call := func(tool, dossierID string) pipeline.Input {
		args, err := json.Marshal(map[string]any{
			"resource":          poolType + ":" + dossierID,
			"name":              docName,
			"text":              "text derived from " + source,
			"based_on_revision": 0,
		})
		require.NoError(t, err)
		return pipeline.Input{
			Point: pipeline.PreToolCall,
			Tool:  &pipeline.ToolCallInfo{Name: tool, UseID: "toolu-doc-leak-write", Args: args},
		}
	}

	t.Run("the audiences are what the tuples say", func(t *testing.T) {
		// LookupSubjects answers bare user ids.
		for _, c := range []struct {
			id, perm string
			want     []string
		}{
			{source, memory.PermissionViewDocument, []string{alice}},
			{wider, memory.PermissionViewDocument, []string{alice, bob}},
			{wider, memory.PermissionViewMemory, []string{alice}},
			{narrow, memory.PermissionViewDocument, []string{alice}},
			{narrow, memory.PermissionViewMemory, []string{alice, bob}},
		} {
			got, err := lookup(ctx, poolType+":"+c.id, c.perm)
			require.NoError(t, err)
			assert.ElementsMatch(t, c.want, got, "%s:%s#%s", poolType, c.id, c.perm)
		}
	})

	t.Run("a write into a wider document audience is refused without asking an approver", func(t *testing.T) {
		asked = 0
		d := gate(documentWrites).Eval(ctx, call(meta.WriteDocumentToolName, wider))
		assert.Equal(t, pipeline.Deny, d.Verdict, "reason: %s", d.Reason)
		assert.Nil(t, d.Approval, "a document write must not raise an approval")
		assert.Zero(t, asked, "no approver may be asked")
		assert.Contains(t, d.Reason, bob, "the refusal must name who the write would newly expose the data to")

		// The gate is the only thing in the way: the session holds
		// write_document on the destination and the door admits the write.
		writer.writeOK(t, resourceScope(t, poolType, wider), docName, 1,
			"written past the gate, to show the door admits it", "")
	})

	t.Run("a write into a document audience no wider than what was read is allowed", func(t *testing.T) {
		asked = 0
		d := gate(documentWrites).Eval(ctx, call(meta.WriteDocumentToolName, narrow))
		assert.NotEqual(t, pipeline.Deny, d.Verdict, "reason: %s", d.Reason)
		assert.Nil(t, d.Approval)
		assert.Zero(t, asked)

		writer.writeOK(t, resourceScope(t, poolType, narrow), docName, 1, "text derived from "+source, "")
	})

	t.Run("the fixture discriminates: the same writes measured under view_memory get the opposite verdicts", func(t *testing.T) {
		// record_observation's declaration names no permission, so it measures
		// view_memory. These are the verdicts the two subtests above would have
		// seen if the document gate expanded view_memory, and both would have
		// failed.
		asked = 0
		d := gate(observationWrites).Eval(ctx, call(meta.RecordObservationToolName, wider))
		assert.NotEqual(t, pipeline.Deny, d.Verdict, "view_memory on %s adds no reader; reason: %s", wider, d.Reason)
		d = gate(observationWrites).Eval(ctx, call(meta.RecordObservationToolName, narrow))
		assert.Equal(t, pipeline.Deny, d.Verdict, "view_memory on %s adds %s", narrow, bob)
		assert.Zero(t, asked)
	})
}

// relate writes dossier:<id>#<relation>@user:<userID>.
func relate(t *testing.T, h *e2e.Harness, dossierID, relation, userID string) {
	t.Helper()
	_, err := h.SpiceDB.Writer(e2e.E2EHarnessSource).WriteRelationships(context.Background(),
		&spicedbv1.WriteRelationshipsRequest{
			Updates: []*spicedbv1.RelationshipUpdate{{
				Operation: spicedbv1.RelationshipUpdate_OPERATION_TOUCH,
				Relationship: &spicedbv1.Relationship{
					Resource: &spicedbv1.ObjectReference{ObjectType: poolType, ObjectId: dossierID},
					Relation: relation,
					Subject: &spicedbv1.SubjectReference{
						Object: &spicedbv1.ObjectReference{ObjectType: "user", ObjectId: userID},
					},
				},
			}},
		})
	require.NoError(t, err, "write %s:%s#%s@user:%s", poolType, dossierID, relation, userID)
}

// dossierWithoutViewDocument is 02-mcpserver.yaml's MCPServer with
// view_document removed and nothing else changed, so the refusal it causes can
// only be about that permission.
const dossierWithoutViewDocument = `
apiVersion: agentprimitives.authzed.com/v1alpha1
kind: MCPServer
metadata:
  name: dossier-records
  namespace: default
spec:
  name: dossier-records
  version: v1
  intent: "Fixture resource type for the resource-memory pool e2e scenario."
  server:
    url: "{{MCP_URL}}"
    transport: http
  auth:
    credential: dossier-mcp-bearer
  spicedbSchema:
    resources:
      - name: dossier
        standing: required
        approverPermission: owner
        relations:
          - name: owner_ref
            subjectType: user
          - name: audience
            subjectType: user
          - name: doc_audience
            subjectType: user
        permissions:
          - name: owner
            expr: owner_ref
          - name: view_memory
            expr: audience + owner_ref
          - name: read
            expr: owner_ref
          - name: write_memory
            expr: owner_ref
          - name: write_document
            expr: owner_ref
  tools:
    - name: get_dossier
      intent: "Fetch a dossier by its id."
      args:
        allowedFields: [id]
      permission:
        stateImpact: stateless
      effects:
        readOnly: true
        idempotent: true
`

// docEnv is one document scenario's harness, handler and token registry.
type docEnv struct {
	h   *e2e.Harness
	reg *tokens.Registry
	srv *httptest.Server
}

// startDocumentScenario starts the dossier fixture, waits until all three of
// its slot relations are composed, and serves the memory handler over it.
//
// verifyOnWrite builds the handler over a fresh facade that verifies
// provenance on every append-only write, with the session keys the registry
// holds, as the operator's facade does. Otherwise the handler is over the
// harness's own facade, which verifies nothing.
func startDocumentScenario(t *testing.T, verifyOnWrite bool) *docEnv {
	t.Helper()
	h := e2e.Start(t, e2e.Options{
		AgentDir:       e2e.TestdataDir("agent-dossier-pool-e2e"),
		DefaultTimeout: 60 * time.Second,
	})
	// The MCPServer controller probes the live server for the fixture's one
	// tool before reporting Valid; see the read scenario.
	h.MCP.OnTool("get_dossier", func(_ map[string]any) any { return map[string]any{"id": "d"} })
	h.WaitForAgentClassValid(fixtureClass, 60*time.Second)
	h.WaitForAgentClassValid(writeFixtureClass, 60*time.Second)
	h.WaitForAgentClassValid(docFixtureClass, 60*time.Second)
	h.WaitForComposedSchema(60*time.Second, []e2e.SchemaRel{
		{Definition: poolType, Relation: authz.SlotGrantRelationName(slotPermission)},
		{Definition: poolType, Relation: authz.SlotGrantRelationName(writeSlotPermission)},
		{Definition: poolType, Relation: authz.SlotGrantRelationName(docSlotPermission)},
	})

	reg := tokens.NewRegistry()
	var mem memory.Memory = h.Memory()
	if verifyOnWrite {
		mem = memory.NewLocal(memoryinmem.NewBackend(),
			memory.WithProvenanceVerifier(provenance.NewWriteVerifier(reg)))
	}
	srv := httptest.NewServer(httpsrv.NewHandler(mem, reg, httpsrv.WithPools(h.SpiceDB.Pools())))
	t.Cleanup(srv.Close)
	return &docEnv{h: h, reg: reg, srv: srv}
}

// docSession is one session as a runner would hold it: a bearer, the plain
// client, and the signing wrapper over it with the session's own key, which
// the registry knows as the operator's would.
type docSession struct {
	ns, name, token string
	own             memory.Scope
	client          *httpclient.Client
	signed          *provenance.SigningMemory
	signer          *provenance.Signer
}

func (env *docEnv) session(t *testing.T, name string) *docSession {
	t.Helper()
	const ns = "default"
	token := "bearer-for-" + name
	env.reg.Set(memory.NamespacedName{Namespace: ns, Name: name}, token, "")

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer := provenance.NewSigner(priv, provenance.SessionPublisher(ns, name))
	env.reg.SetPublisherKey(signer.Publisher(), signer.KeyID(), pub)

	c := httpclient.New(env.srv.URL, token)
	return &docSession{
		ns: ns, name: name, token: token,
		own:    memory.Scope{Kind: "session", ID: ns + "/" + name},
		client: c,
		signed: provenance.NewSigningMemory(c, signer),
		signer: signer,
	}
}

// grant writes s's slot grant on pool under permission.
func (env *docEnv) grant(t *testing.T, pool memory.Scope, permission string, s *docSession) {
	t.Helper()
	objType, objID, ok := strings.Cut(pool.ID, ":")
	require.True(t, ok, "pool id %q", pool.ID)
	grantSlot(t, env.h, objType, objID, permission, s.ns, s.name)
}

func (s *docSession) sessionID() string { return s.ns + "/" + s.name }
func (s *docSession) publisher() string { return s.signer.Publisher() }

// entry builds one revision authored by s, as the write_document tool does.
func (s *docSession) entry(t *testing.T, name string, revision int, text string) memory.Entry {
	t.Helper()
	return s.entryWithSummary(t, name, revision, text, "")
}

func (s *docSession) entryWithSummary(t *testing.T, name string, revision int, text, summary string) memory.Entry {
	t.Helper()
	e, err := documentrevision.NewEntry(documentrevision.Content{
		Name:     name,
		Revision: revision,
		Text:     text,
		Summary:  summary,
		Author: documentrevision.Author{
			Session:    s.sessionID(),
			AgentClass: docFixtureClass,
			Subject:    docRequester,
		},
	})
	require.NoError(t, err, "documentrevision.NewEntry")
	return e
}

// write signs and writes one revision into pool, returning the error rather
// than requiring success.
func (s *docSession) write(t *testing.T, pool memory.Scope, name string, revision int, text, summary string) (memory.Entry, error) {
	t.Helper()
	return s.signed.PutToPool(context.Background(), s.own, pool, s.entryWithSummary(t, name, revision, text, summary))
}

// writeOK is write that requires the revision to land where it was addressed.
func (s *docSession) writeOK(t *testing.T, pool memory.Scope, name string, revision int, text, summary string) {
	t.Helper()
	stored, err := s.write(t, pool, name, revision, text, summary)
	require.NoError(t, err, "%s writes revision %d of %q into %s", s.name, revision, name, pool.ID)
	require.Equal(t, pool, stored.Scope, "the revision must land in the pool it was addressed to")
}

// latest reads the latest revision of name, requiring it to exist.
func (s *docSession) latest(t *testing.T, pool memory.Scope, name string) documentrevision.Content {
	t.Helper()
	return s.revision(t, pool, name, 0)
}

// revision reads one revision of name (0 for the latest), requiring it to
// exist.
func (s *docSession) revision(t *testing.T, pool memory.Scope, name string, revision int) documentrevision.Content {
	t.Helper()
	e, found, err := s.signed.GetDocument(context.Background(), s.own, pool, name, revision)
	require.NoError(t, err, "%s reads %q revision %d from %s", s.name, name, revision, pool.ID)
	require.True(t, found, "%s reads %q revision %d from %s", s.name, name, revision, pool.ID)
	c, err := documentrevision.Decode(e)
	require.NoError(t, err)
	return c
}

// nameRev is a listing reduced to what the assertions compare.
type nameRev struct {
	Name     string
	Revision int
}

// list reads the pool's documents, sorted by name.
func (s *docSession) list(t *testing.T, pool memory.Scope) []nameRev {
	t.Helper()
	docs, err := s.signed.ListDocuments(context.Background(), s.own, pool)
	require.NoError(t, err, "%s lists documents in %s", s.name, pool.ID)
	out := []nameRev{}
	for _, d := range docs {
		out = append(out, nameRev{d.Name, d.Revision})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// withScope returns e addressed to scope, for a write by Put rather than
// PutToPool.
func withScope(e memory.Entry, scope memory.Scope) memory.Entry {
	e.Scope = scope
	return e
}

// labelEntry builds a label entry at id in pool.
func labelEntry(t *testing.T, pool memory.Scope, id, text string) memory.Entry {
	t.Helper()
	objType, objID, _ := strings.Cut(pool.ID, ":")
	content, err := json.Marshal(label.Label{ResourceType: objType, ResourceID: objID, Label: text})
	require.NoError(t, err)
	return memory.Entry{
		Scope:     pool,
		Kind:      label.KindName,
		ID:        id,
		CreatedAt: time.Now().UTC(),
		Content:   content,
	}
}

// assertStatus requires err to be a refusal the server answered with want.
func assertStatus(t *testing.T, err error, want int) {
	t.Helper()
	require.Error(t, err, "expected a %d refusal", want)
	got, ok := httpclient.StatusCode(err)
	require.True(t, ok, "expected an HTTP refusal, got %v", err)
	assert.Equal(t, want, got, "refusal: %v", err)
}
