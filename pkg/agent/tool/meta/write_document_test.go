package meta_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/sentinel"
)

// fakeDocumentPool is the three document tools' sess.Mem double: a
// tool.MemoryQuerier (unused), a memory.PoolWriter and a memory.DocumentReader
// over one in-memory pool. It stores what PutToPool is handed, so a test can
// read back exactly what the tool built; putErr, getErr and listErr make the
// corresponding call fail instead.
type fakeDocumentPool struct {
	// docs maps a document name to its revisions, oldest first.
	docs map[string][]memory.Entry

	puts     []memory.Entry
	putPools []memory.Scope
	putErr   error
	getErr   error
	listErr  error

	// gets records each GetDocument call's pool, name and revision.
	gets []string
}

func newFakeDocumentPool() *fakeDocumentPool {
	return &fakeDocumentPool{docs: map[string][]memory.Entry{}}
}

func (f *fakeDocumentPool) Query(context.Context, memory.Query) (memory.QueryResult, error) {
	return memory.QueryResult{}, nil
}

func (f *fakeDocumentPool) Search(context.Context, memory.SearchRequest) (memory.MergedSearchResult, error) {
	return memory.MergedSearchResult{}, nil
}

func (f *fakeDocumentPool) PutToPool(_ context.Context, _, poolScope memory.Scope, e memory.Entry) (memory.Entry, error) {
	f.puts = append(f.puts, e)
	f.putPools = append(f.putPools, poolScope)
	if f.putErr != nil {
		return memory.Entry{}, f.putErr
	}
	c, err := documentrevision.Decode(e)
	if err != nil {
		return memory.Entry{}, err
	}
	e.Scope = poolScope
	f.docs[c.Name] = append(f.docs[c.Name], e)
	return e, nil
}

func (f *fakeDocumentPool) GetDocument(_ context.Context, _, poolScope memory.Scope, name string, revision int) (memory.Entry, bool, error) {
	f.gets = append(f.gets, fmt.Sprintf("%s/%s@%d", poolScope.ID, name, revision))
	if f.getErr != nil {
		return memory.Entry{}, false, f.getErr
	}
	revs := f.docs[name]
	if len(revs) == 0 {
		return memory.Entry{}, false, nil
	}
	if revision == 0 {
		return revs[len(revs)-1], true, nil
	}
	if revision > len(revs) {
		return memory.Entry{}, false, nil
	}
	return revs[revision-1], true, nil
}

func (f *fakeDocumentPool) ListDocuments(context.Context, memory.Scope, memory.Scope) ([]memory.DocumentSummary, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	// In map order — a different sequence from call to call — so a tool that
	// relays the backend's order rather than choosing its own is caught, by
	// TestListDocuments and by the determinism sweep.
	var out []memory.DocumentSummary
	for name, revs := range f.docs {
		last := revs[len(revs)-1]
		out = append(out, memory.DocumentSummary{Name: name, Revision: len(revs), CreatedAt: last.CreatedAt})
	}
	return out, nil
}

// seed stores revisions 1..len(texts) of name, written at fixed times.
func (f *fakeDocumentPool) seed(t *testing.T, name string, texts ...string) {
	t.Helper()
	for i, text := range texts {
		e, err := documentrevision.NewEntry(documentrevision.Content{
			Name: name, Revision: i + 1, Text: text, Summary: fmt.Sprintf("revision %d", i+1),
			Author: documentrevision.Author{Session: "default/other", AgentClass: "learner", Subject: "user:x"},
		})
		require.NoError(t, err)
		e.CreatedAt = time.Date(2026, 12, 1, 10, 0, i, 0, time.UTC)
		f.docs[name] = append(f.docs[name], e)
	}
}

// documentSession is the session the document tests run as.
func documentSession(mem tool.MemoryQuerier) *tool.SessionContext {
	return &tool.SessionContext{
		Namespace:     "default",
		Name:          "s1",
		AgentClass:    "learner",
		ActingSubject: func() string { return "user:a@b.c" },
		Mem:           mem,
	}
}

// clientError returns the error the real memory client gives for a pool write
// the server answered with status and, when sent is non-nil, that sentinel's
// wire code. It goes through httpclient rather than constructing an error,
// because what the tool must recognise is whatever that client produces — a
// fake error that merely looks right would keep passing after the client
// changed.
func clientError(t *testing.T, status int, sent error) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if sent != nil {
			_, code, ok := sentinel.StatusAndCode(sent)
			require.True(t, ok, "the sentinel must have a wire mapping")
			w.Header().Set(sentinel.Header, code)
		}
		http.Error(w, "refused", status)
	}))
	t.Cleanup(srv.Close)
	_, err := httpclient.New(srv.URL, "tok").PutToPool(context.Background(),
		memory.Scope{Kind: "session", ID: "default/s1"},
		memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:d-1"},
		memory.Entry{Kind: documentrevision.KindName, ID: documentrevision.EntryID("lore", 3)})
	require.Error(t, err)
	return err
}

func writeDocument(t *testing.T, sess *tool.SessionContext, args string) tool.Result {
	t.Helper()
	res, err := meta.NewWriteDocument().Execute(context.Background(), json.RawMessage(args), sess)
	require.NoError(t, err)
	return res
}

const writeLoreRev2 = `{"resource":"dossier:d-1","name":"lore","text":"new body","based_on_revision":2,"summary":"add the second section"}`

func TestWriteDocumentBuildsTheNextRevisionWithTheSessionAuthor(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.seed(t, "lore", "one", "two")

	res := writeDocument(t, documentSession(pool), writeLoreRev2)

	require.False(t, res.IsError, res.Content)
	require.Len(t, pool.puts, 1)
	put := pool.puts[0]
	assert.Equal(t, memory.Scope{Kind: memory.ScopeKindResource, ID: "dossier:d-1"}, pool.putPools[0])
	assert.Equal(t, documentrevision.KindName, put.Kind)
	assert.Equal(t, documentrevision.EntryID("lore", 3), put.ID)
	assert.False(t, put.CreatedAt.IsZero(), "EntryDigest signs CreatedAt; NewEntry must have stamped it")

	c, err := documentrevision.Decode(put)
	require.NoError(t, err)
	assert.Equal(t, 3, c.Revision)
	assert.Equal(t, "lore", c.Name)
	assert.Equal(t, "new body", c.Text)
	assert.Equal(t, "add the second section", c.Summary)
	assert.Equal(t, documentrevision.Author{Session: "default/s1", AgentClass: "learner", Subject: "user:a@b.c"}, c.Author)

	assert.JSONEq(t, `{"resource":"dossier:d-1","name":"lore","revision":3}`, res.Content)
	assert.True(t, res.Trusted, "the result names only the caller's own arguments and a number")
}

// The acting subject is read when the write happens, not when the session
// context was built: in a shared thread the requester changes from turn to
// turn, and the revision belongs to whoever asked for it.
func TestWriteDocumentReadsTheActingSubjectAtWriteTime(t *testing.T) {
	pool := newFakeDocumentPool()
	sess := documentSession(pool)
	who := "user:first"
	sess.ActingSubject = func() string { return who }

	who = "user:second"
	res := writeDocument(t, sess, `{"resource":"dossier:d-1","name":"lore","text":"body","based_on_revision":0,"summary":"start"}`)

	require.False(t, res.IsError, res.Content)
	c, err := documentrevision.Decode(pool.puts[0])
	require.NoError(t, err)
	assert.Equal(t, "user:second", c.Author.Subject)
	assert.Equal(t, 1, c.Revision, "based_on_revision 0 creates the document at revision 1")
}

// The refusal says the document moved on and nothing else: not its text, and
// not its revision number, which a writer outside the view_document audience
// could otherwise collect by probing with stale writes.
func TestWriteDocumentConflictNamesNoRevision(t *testing.T) {
	cases := []struct {
		name string
		err  func(t *testing.T) error
	}{
		{
			// What the real client returns for a stale write: a bare 409, no
			// sentinel. errors.Is(err, memory.ErrAppendOnlyConflict) is false.
			name: "stale write over the wire",
			err:  func(t *testing.T) error { return clientError(t, http.StatusConflict, nil) },
		},
		{
			// A skipped-ahead write over the wire: 409 rebuilt as the gap sentinel.
			name: "gap over the wire",
			err: func(t *testing.T) error {
				return clientError(t, http.StatusConflict, documentrevision.ErrDocumentRevisionGap)
			},
		},
		{
			// An in-process facade's Local.Put refusing the append-only write.
			name: "in-process append-only conflict",
			err: func(*testing.T) error {
				return fmt.Errorf("put: %w", memory.ErrAppendOnlyConflict)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := newFakeDocumentPool()
			pool.seed(t, "lore", "one", "two", "three", "four", "SECRET")
			pool.putErr = tc.err(t)

			res := writeDocument(t, documentSession(pool), writeLoreRev2)

			assert.True(t, res.IsError)
			assert.Equal(t,
				`write_document: "lore" on dossier:d-1 has moved on since the revision this write was based on. Read it again and base your change on the revision it returns.`,
				res.Content)
			assert.NotRegexp(t, `[0-9]`, strings.TrimPrefix(res.Content, `write_document: "lore" on dossier:d-1`),
				"no revision number, the current one or any other")
			assert.NotContains(t, res.Content, "SECRET", "a refusal must never carry document text")
			assert.NotContains(t, res.Content, "new body", "a refusal must never echo the text either")
			assert.True(t, res.Trusted, "the refusal is composed by the platform from validated values")
			assert.Equal(t, []string{"dossier:d-1/lore@0"}, pool.gets, "the latest revision is looked up once")
		})
	}
}

// A conflict on a document that turns out not to exist (written ahead of a
// revision 1 nobody wrote) says how to create it rather than naming a
// revision 0.
func TestWriteDocumentGapOnAMissingDocumentSaysHowToCreateIt(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.putErr = clientError(t, http.StatusConflict, documentrevision.ErrDocumentRevisionGap)

	res := writeDocument(t, documentSession(pool), writeLoreRev2)

	assert.True(t, res.IsError)
	assert.Contains(t, res.Content, "does not exist yet")
	assert.Contains(t, res.Content, "based_on_revision 0")
}

// When the latest revision cannot be read back after a conflict, the refusal
// still says the document moved on, and still carries no text.
func TestWriteDocumentConflictWhoseLatestCannotBeRead(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.seed(t, "lore", "SECRET")
	pool.putErr = clientError(t, http.StatusConflict, nil)
	pool.getErr = errors.New("transport down")

	res := writeDocument(t, documentSession(pool), writeLoreRev2)

	assert.True(t, res.IsError)
	assert.Contains(t, res.Content, "has moved on")
	assert.NotContains(t, res.Content, "SECRET")
	assert.False(t, res.Trusted, "a transport error's text is not platform-authored")
}

// A refusal that is not a conflict is reported as the error it is, not as
// "moved on".
func TestWriteDocumentSurfacesOtherRefusals(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.putErr = clientError(t, http.StatusForbidden, nil)

	res := writeDocument(t, documentSession(pool), writeLoreRev2)

	assert.True(t, res.IsError)
	assert.NotContains(t, res.Content, "moved on")
	assert.Contains(t, res.Content, "403")
	assert.Empty(t, pool.gets, "only a conflict looks the latest revision up")
}

func TestWriteDocumentRefusesBeforeWriting(t *testing.T) {
	cases := map[string]string{
		"bad name":                   `{"resource":"dossier:d-1","name":"Lore","text":"x","based_on_revision":0,"summary":"s"}`,
		"blank text":                 `{"resource":"dossier:d-1","name":"lore","text":"  \n","based_on_revision":0,"summary":"s"}`,
		"text over MaxTextBytes":     `{"resource":"dossier:d-1","name":"lore","text":"` + strings.Repeat("x", documentrevision.MaxTextBytes+1) + `","based_on_revision":0,"summary":"s"}`,
		"negative based_on_revision": `{"resource":"dossier:d-1","name":"lore","text":"x","based_on_revision":-1,"summary":"s"}`,
		"missing based_on_revision":  `{"resource":"dossier:d-1","name":"lore","text":"x","summary":"s"}`,
		"bad resource ref":           `{"resource":"dossier","name":"lore","text":"x","based_on_revision":0,"summary":"s"}`,
		"blank summary":              `{"resource":"dossier:d-1","name":"lore","text":"x","based_on_revision":0,"summary":" "}`,
		"missing summary":            `{"resource":"dossier:d-1","name":"lore","text":"x","based_on_revision":0}`,
		"summary over the cap":       `{"resource":"dossier:d-1","name":"lore","text":"x","based_on_revision":0,"summary":"` + strings.Repeat("s", documentrevision.MaxSummaryBytes+1) + `"}`,
		"not JSON":                   `{"resource":`,
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			pool := newFakeDocumentPool()
			res := writeDocument(t, documentSession(pool), args)
			assert.True(t, res.IsError)
			assert.Empty(t, pool.puts, "a refused call must not reach the write path")
			assert.Less(t, len(res.Content), 1024, "a refusal must not echo the text back")
		})
	}
}

// The author comes from the session. A session that cannot say who it is
// refuses rather than storing a revision nobody wrote.
func TestWriteDocumentRefusesWithoutAnAuthor(t *testing.T) {
	cases := map[string]func(*tool.SessionContext){
		"no agent class":         func(s *tool.SessionContext) { s.AgentClass = "" },
		"no acting subject func": func(s *tool.SessionContext) { s.ActingSubject = nil },
		"empty acting subject":   func(s *tool.SessionContext) { s.ActingSubject = func() string { return "" } },
		"no session name":        func(s *tool.SessionContext) { s.Name = "" },
		"no session namespace":   func(s *tool.SessionContext) { s.Namespace = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			pool := newFakeDocumentPool()
			sess := documentSession(pool)
			mutate(sess)
			res := writeDocument(t, sess, writeLoreRev2)
			assert.True(t, res.IsError)
			assert.True(t, res.Trusted)
			assert.Empty(t, pool.puts)
		})
	}
}

func TestWriteDocumentHasNoAuthorArgument(t *testing.T) {
	var schema struct {
		AdditionalProperties *bool                      `json:"additionalProperties"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             []string                   `json:"required"`
	}
	require.NoError(t, json.Unmarshal(meta.NewWriteDocument().InputSchema(), &schema))
	require.NotNil(t, schema.AdditionalProperties)
	assert.False(t, *schema.AdditionalProperties, "no undeclared argument may be accepted")
	for _, forbidden := range []string{"author", "session", "subject", "agent_class", "agentClass"} {
		assert.NotContains(t, schema.Properties, forbidden)
	}
	assert.ElementsMatch(t, []string{"resource", "name", "text", "based_on_revision", "summary"}, schema.Required)

	// And an author smuggled into the call anyway is ignored.
	pool := newFakeDocumentPool()
	res := writeDocument(t, documentSession(pool),
		`{"resource":"dossier:d-1","name":"lore","text":"x","based_on_revision":0,"summary":"s","author":{"session":"default/other","agentClass":"x","subject":"user:mallory"}}`)
	require.False(t, res.IsError, res.Content)
	c, err := documentrevision.Decode(pool.puts[0])
	require.NoError(t, err)
	assert.Equal(t, documentrevision.Author{Session: "default/s1", AgentClass: "learner", Subject: "user:a@b.c"}, c.Author)
}

// All three tools claim no authorization of their own and route through the
// contained pipeline, where the information-leakage gates run.
func TestDocumentToolsAreStatelessMetaAndPipelineRouted(t *testing.T) {
	for _, tl := range []tool.Tool{meta.NewReadDocument(), meta.NewWriteDocument(), meta.NewListDocuments()} {
		t.Run(tl.Name(), func(t *testing.T) {
			assert.Equal(t, tool.KindMeta, tl.Kind())
			perm := tl.Permission()
			assert.Equal(t, authz.Stateless, perm.StateImpact)
			assert.Nil(t, perm.Check)
			pr, ok := tl.(tool.PipelineRouted)
			require.True(t, ok)
			assert.True(t, pr.PipelineRouted())
		})
	}
	assert.Equal(t, "read_document", meta.ReadDocumentToolName)
	assert.Equal(t, "write_document", meta.WriteDocumentToolName)
	assert.Equal(t, "list_documents", meta.ListDocumentsToolName)
}

func TestToolsRefuseWithoutAPoolBackend(t *testing.T) {
	calls := map[string]struct {
		tl   tool.Tool
		args string
	}{
		"read_document":  {meta.NewReadDocument(), `{"resource":"dossier:d-1","name":"lore"}`},
		"write_document": {meta.NewWriteDocument(), writeLoreRev2},
		"list_documents": {meta.NewListDocuments(), `{"resource":"dossier:d-1"}`},
	}
	for name, c := range calls {
		t.Run(name+": backend without the interfaces", func(t *testing.T) {
			res, err := c.tl.Execute(context.Background(), json.RawMessage(c.args), documentSession(queryOnlyMem{}))
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.True(t, res.Trusted)
			assert.Contains(t, res.Content, "does not support")
		})
		t.Run(name+": no memory at all", func(t *testing.T) {
			res, err := c.tl.Execute(context.Background(), json.RawMessage(c.args), nil)
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.True(t, res.Trusted)
		})
	}
}
