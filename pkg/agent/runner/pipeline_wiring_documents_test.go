package runner

// The information-leakage declarations for the three document tools, run
// against the REAL production declarations (memoryPoolReadsDecl,
// memoryPoolWritesDecl), the REAL hooks, and, where a result is needed, the
// REAL tool's own output, so the declaration cannot drift from the format it
// parses.
//
// A resource's documents have their own audience, view_document, separate from
// its pool's view_memory. Reading or listing documents taints the session with
// view_document on the resource; writing one is measured against
// view_document on the destination.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	"github.com/authzed/openagentprimitives/pkg/authz/hooks"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/infoleakagetaint"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// documentsTestPool is the document tools' sess.Mem double for this package:
// one in-memory pool that serves reads and listings, and accepts writes unless
// putErr is set.
type documentsTestPool struct {
	docs     map[string][]memory.Entry
	putPools []memory.Scope
	putErr   error
}

func newDocumentsTestPool() *documentsTestPool {
	return &documentsTestPool{docs: map[string][]memory.Entry{}}
}

func (p *documentsTestPool) Query(context.Context, memory.Query) (memory.QueryResult, error) {
	return memory.QueryResult{}, nil
}

func (p *documentsTestPool) Search(context.Context, memory.SearchRequest) (memory.MergedSearchResult, error) {
	return memory.MergedSearchResult{}, nil
}

func (p *documentsTestPool) PutToPool(_ context.Context, _, pool memory.Scope, e memory.Entry) (memory.Entry, error) {
	p.putPools = append(p.putPools, pool)
	if p.putErr != nil {
		return memory.Entry{}, p.putErr
	}
	return e, nil
}

func (p *documentsTestPool) GetDocument(_ context.Context, _, _ memory.Scope, name string, revision int) (memory.Entry, bool, error) {
	revs := p.docs[name]
	if len(revs) == 0 || revision > len(revs) {
		return memory.Entry{}, false, nil
	}
	if revision == 0 {
		return revs[len(revs)-1], true, nil
	}
	return revs[revision-1], true, nil
}

func (p *documentsTestPool) ListDocuments(context.Context, memory.Scope, memory.Scope) ([]memory.DocumentSummary, error) {
	var out []memory.DocumentSummary
	for name, revs := range p.docs {
		out = append(out, memory.DocumentSummary{Name: name, Revision: len(revs), CreatedAt: revs[len(revs)-1].CreatedAt})
	}
	return out, nil
}

func (p *documentsTestPool) seed(t *testing.T, name string, texts ...string) {
	t.Helper()
	for i, text := range texts {
		e, err := documentrevision.NewEntry(documentrevision.Content{
			Name: name, Revision: i + 1, Text: text, Summary: fmt.Sprintf("revision %d", i+1),
			Author: documentrevision.Author{Session: "ns-a/other", AgentClass: "learner", Subject: "user:x"},
		})
		require.NoError(t, err)
		e.CreatedAt = time.Date(2026, 12, 1, 10, 0, i, 0, time.UTC)
		p.docs[name] = append(p.docs[name], e)
	}
}

func documentsTestSession(mem tool.MemoryQuerier) *tool.SessionContext {
	return &tool.SessionContext{
		Namespace:     "ns-a",
		Name:          "sess-a",
		AgentClass:    "learner",
		ActingSubject: func() string { return "user:a" },
		Mem:           mem,
	}
}

// runDocumentTool executes the real tool and returns its result, which must
// not be an error.
func runDocumentTool(t *testing.T, tl tool.Tool, mem tool.MemoryQuerier, args string) string {
	t.Helper()
	res, err := tl.Execute(context.Background(), json.RawMessage(args), documentsTestSession(mem))
	require.NoError(t, err)
	require.False(t, res.IsError, "tool result: %s", res.Content)
	return res.Content
}

// taintAppendedFor runs the real info_leak_read hook, over the production read
// declaration, on one finished call and returns what it appended to the
// session's taint.
func taintAppendedFor(t *testing.T, toolName, args, result string, isError bool) ([]infoleakagetaint.TaintRecord, pipeline.Decision) {
	t.Helper()
	l := &Loop{SessionKey: memory.NamespacedName{Namespace: "ns-a", Name: "sess-a"}}
	var appended []infoleakagetaint.TaintRecord
	rd := l.infoLeakReadDeps()
	rd.Mode = "enforcing"
	rd.AppendTaint = func(_ context.Context, r infoleakagetaint.TaintRecord) error {
		appended = append(appended, r)
		return nil
	}
	dec := hooks.NewInfoLeakRead(rd).Eval(context.Background(), pipeline.Input{
		Point: pipeline.PostToolCall,
		Tool: &pipeline.ToolCallInfo{
			Name:    toolName,
			Args:    json.RawMessage(args),
			UseID:   "toolu_doc_1",
			Result:  result,
			IsError: isError,
		},
	})
	return appended, dec
}

// assertTaintsViewDocument checks one result through both layers: the
// declaration's own answer, and the taint the real read hook records from it.
func assertTaintsViewDocument(t *testing.T, toolName, args, result string) {
	t.Helper()
	l := &Loop{SessionKey: memory.NamespacedName{Namespace: "ns-a", Name: "sess-a"}}
	decl := l.memoryPoolReadsDecl(toolName)
	require.NotNil(t, decl)
	require.NotNil(t, decl.ResultResources)

	got, err := decl.ResultResources(result)
	require.NoError(t, err)
	assert.Equal(t, []hooks.ToolReadResource{{
		Type: "dossier", ID: "d-1", Permission: memory.PermissionViewDocument, Content: result,
	}}, got)

	appended, dec := taintAppendedFor(t, toolName, args, result, false)
	require.Equal(t, pipeline.Allow, dec.Verdict, "reason=%q", dec.Reason)
	require.Len(t, appended, 1)
	assert.Equal(t, "dossier", appended[0].ResourceType)
	assert.Equal(t, "d-1", appended[0].ResourceID)
	assert.Equal(t, memory.PermissionViewDocument, appended[0].Permission,
		"a document's audience is view_document, never the pool's view_memory")
	assert.Equal(t, toolName, appended[0].ToolName)
}

func TestReadDocumentTaintsWithViewDocument(t *testing.T) {
	pool := newDocumentsTestPool()
	pool.seed(t, "lore", "first", "second")

	t.Run("a document that exists", func(t *testing.T) {
		args := `{"resource":"dossier:d-1","name":"lore"}`
		result := runDocumentTool(t, meta.NewReadDocument(), pool, args)
		require.Contains(t, result, "second", "fixture: the result carries the document's text")
		assertTaintsViewDocument(t, meta.ReadDocumentToolName, args, result)
	})

	// "No such document" still tells the session a fact about the resource,
	// so it taints exactly as a read that found one does.
	t.Run("a document that does not exist", func(t *testing.T) {
		args := `{"resource":"dossier:d-1","name":"missing"}`
		result := runDocumentTool(t, meta.NewReadDocument(), pool, args)
		require.Contains(t, result, `"exists":false`)
		assertTaintsViewDocument(t, meta.ReadDocumentToolName, args, result)
	})

	t.Run("a revision that does not exist", func(t *testing.T) {
		args := `{"resource":"dossier:d-1","name":"lore","revision":9}`
		result := runDocumentTool(t, meta.NewReadDocument(), pool, args)
		require.Contains(t, result, `"exists":false`)
		assertTaintsViewDocument(t, meta.ReadDocumentToolName, args, result)
	})
}

func TestListDocumentsTaintsWithViewDocument(t *testing.T) {
	args := `{"resource":"dossier:d-1"}`

	t.Run("a resource with documents", func(t *testing.T) {
		pool := newDocumentsTestPool()
		pool.seed(t, "lore", "first")
		result := runDocumentTool(t, meta.NewListDocuments(), pool, args)
		require.Contains(t, result, `"lore"`)
		assertTaintsViewDocument(t, meta.ListDocumentsToolName, args, result)
	})

	// An empty listing says the resource holds no documents, which is still
	// something only its view_document audience may learn.
	t.Run("a resource with none", func(t *testing.T) {
		result := runDocumentTool(t, meta.NewListDocuments(), newDocumentsTestPool(), args)
		require.Contains(t, result, `"documents":[]`)
		assertTaintsViewDocument(t, meta.ListDocumentsToolName, args, result)
	})
}

// A successful read or listing that does not name its resource cannot be
// attributed, and declaring these tools is what took their coarse floor
// away, so the result is refused rather than passed untainted.
func TestADocumentResultWithNoResourceIsUnattributable(t *testing.T) {
	l := &Loop{SessionKey: memory.NamespacedName{Namespace: "ns-a", Name: "sess-a"}}
	for _, name := range []string{meta.ReadDocumentToolName, meta.ListDocumentsToolName} {
		for _, result := range []string{
			`{"name":"lore","text":"t"}`,
			`{"resource":"","documents":[]}`,
			`{"resource":"dossier","documents":[]}`,
			`{"resource":"dossier:a:b","documents":[]}`,
			`null`,
		} {
			t.Run(name+" "+result, func(t *testing.T) {
				_, err := l.memoryPoolReadsDecl(name).ResultResources(result)
				require.Error(t, err)
				assert.True(t, errors.Is(err, hooks.ErrUnattributableResource), "err=%v", err)

				appended, dec := taintAppendedFor(t, name, `{"resource":"dossier:d-1"}`, result, false)
				assert.Equal(t, pipeline.Deny, dec.Verdict, "enforcing withholds an unattributable result")
				assert.Empty(t, appended)
			})
		}
	}
}

// documentLookups is a LookupSubjects over fixed "<resource>#<permission>"
// audiences that records every pair it is asked for and errors on any pair it
// was not given, so a lookup under the wrong permission cannot pass as an
// empty audience.
func documentLookups(audiences map[string][]string, seen *[]string) func(context.Context, string, string) ([]string, error) {
	return func(_ context.Context, resource, permission string) ([]string, error) {
		key := resource + "#" + permission
		*seen = append(*seen, key)
		subs, ok := audiences[key]
		if !ok {
			return nil, fmt.Errorf("unexpected lookup %s", key)
		}
		return subs, nil
	}
}

// productionWriteGate is the audience hook over the production write
// declaration, with the session's accumulated taint fixed.
func productionWriteGate(sessionTaint []infoleakagetaint.TaintRecord, lookup func(context.Context, string, string) ([]string, error)) hooks.InfoLeakAudienceDeps {
	l := &Loop{SessionKey: memory.NamespacedName{Namespace: "ns-a", Name: "sess-a"}}
	return hooks.InfoLeakAudienceDeps{
		Mode:         "enforcing",
		LookupWrites: l.memoryPoolWritesDecl,
		TaintList: func(context.Context) ([]infoleakagetaint.TaintRecord, error) {
			return sessionTaint, nil
		},
		LookupSubjects: lookup,
	}
}

func writeDocumentCall(resource string) pipeline.Input {
	args, err := json.Marshal(map[string]any{
		"resource": resource, "name": "lore", "text": "new text", "based_on_revision": 1, "summary": "s",
	})
	if err != nil {
		panic(err)
	}
	return pipeline.Input{
		Point: pipeline.PreToolCall,
		Tool:  &pipeline.ToolCallInfo{Name: meta.WriteDocumentToolName, Args: args, UseID: "toolu_wd_1"},
	}
}

// The session read a document on dossier:d-1, whose view_document audience
// is {user:a}. Writing a document to dossier:d-2 is judged against
// dossier:d-2's view_document audience, and view_memory is never asked.
func TestWriteDocumentIsGatedOnViewDocumentAudience(t *testing.T) {
	readTaint := []infoleakagetaint.TaintRecord{{
		ResourceType: "dossier", ResourceID: "d-1",
		Permission: memory.PermissionViewDocument, ToolName: meta.ReadDocumentToolName,
	}}

	for _, tc := range []struct {
		name        string
		destination []string
		want        pipeline.Verdict
	}{
		{"a wider audience is refused", []string{"user:a", "user:b"}, pipeline.Deny},
		{"the same audience is allowed", []string{"user:a"}, pipeline.Allow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			lookup := documentLookups(map[string][]string{
				"dossier:d-1#view_document": {"user:a"},
				"dossier:d-2#view_document": tc.destination,
				// Present so that a lookup under view_memory would SUCCEED with an
				// audience that flips the verdict, rather than error: the
				// assertion on seen below is what catches it, not a failed call.
				"dossier:d-2#view_memory": {"user:a"},
			}, &seen)

			dec := hooks.NewInfoLeakAudience(productionWriteGate(readTaint, lookup)).
				Eval(context.Background(), writeDocumentCall("dossier:d-2"))

			assert.Equal(t, tc.want, dec.Verdict, "reason=%q", dec.Reason)
			if tc.want == pipeline.Deny {
				assert.Contains(t, dec.Reason, "dossier:d-2")
				assert.Contains(t, dec.Reason, "user:b", "name who would newly see it")
			} else {
				assert.NotEmpty(t, dec.Audit, "the gate RAN and allowed; a bare Allow is also what a gate that never ran returns")
			}
			assert.Contains(t, seen, "dossier:d-2#view_document")
			assert.NotContains(t, seen, "dossier:d-2#view_memory",
				"a document write's destination audience is view_document, never view_memory")
		})
	}
}

// record_observation's destination is still the pool, whose audience is
// view_memory, and so is a goal write's: the new field defaults, per
// declaration, to what every pool write meant before.
func TestRecordObservationStillGatedOnViewMemory(t *testing.T) {
	poolTaint := []infoleakagetaint.TaintRecord{{
		ResourceType: "dossier", ResourceID: "d-1",
		Permission: memory.PermissionViewMemory, ToolName: meta.SearchMemoryToolName,
	}}

	cases := []struct {
		name string
		tool string
		dest string
	}{
		{"record_observation", meta.RecordObservationToolName, "dossier:d-2"},
		{"a goal write", "update_goal", meta.GoalResourceType + ":g-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Empty(t, (&Loop{}).memoryPoolWritesDecl(tc.tool).AudiencePermission,
				"the empty default is how this declaration means view_memory")

			var seen []string
			lookup := documentLookups(map[string][]string{
				"dossier:d-1#view_memory": {"user:a"},
				tc.dest + "#view_memory":  {"user:a", "user:b"},
				// Present so a lookup under view_document would ALLOW rather than
				// error; seen catches it.
				tc.dest + "#view_document": {"user:a"},
			}, &seen)

			args, err := json.Marshal(map[string]string{"resource": tc.dest, "text": "x"})
			require.NoError(t, err)
			dec := hooks.NewInfoLeakAudience(productionWriteGate(poolTaint, lookup)).Eval(context.Background(), pipeline.Input{
				Point: pipeline.PreToolCall,
				Tool:  &pipeline.ToolCallInfo{Name: tc.tool, Args: args},
			})

			assert.Equal(t, pipeline.Deny, dec.Verdict)
			assert.Contains(t, dec.Reason, "user:b")
			assert.Contains(t, seen, tc.dest+"#view_memory")
			assert.NotContains(t, seen, tc.dest+"#view_document")
		})
	}
}

// A document write is refused with no card, for the reason a pool write is:
// approving a leakage_share widens who may read the resource the session read
// FROM, which is not what anyone deciding this write would be agreeing to.
func TestWriteDocumentNeverAsksAnApprover(t *testing.T) {
	readTaint := []infoleakagetaint.TaintRecord{{
		ResourceType: "dossier", ResourceID: "d-1",
		Permission: memory.PermissionViewDocument, ToolName: meta.ReadDocumentToolName,
	}}
	var seen []string
	d := productionWriteGate(readTaint, documentLookups(map[string][]string{
		"dossier:d-1#view_document": {"user:a"},
		"dossier:d-2#view_document": {"user:a", "user:b"},
	}, &seen))
	asks := 0
	d.BuildApprovalAsk = func(context.Context, []string, []infoleakagetaint.TaintRecord, string) (*pipeline.ApprovalAsk, error) {
		asks++
		return &pipeline.ApprovalAsk{Kind: "leakage_share"}, nil
	}

	dec := hooks.NewInfoLeakAudience(d).Eval(context.Background(), writeDocumentCall("dossier:d-2"))

	assert.Equal(t, pipeline.Deny, dec.Verdict, "a cross-resource document write is refused, not negotiated")
	assert.Nil(t, dec.Approval, "no card may be raised for a document destination")
	assert.Zero(t, asks, "the approval builder must not even be consulted")
	assert.Contains(t, dec.Reason, "user:b")
}

// write_document returns no document text, so it brings nothing into the
// session and must not taint it: neither on success nor on the conflict
// refusal, which looks the latest revision up internally and returns neither
// its text nor its number. Undeclared, the coarse floor would taint the
// session with its own participants and refuse the session's next write.
func TestWriteDocumentDoesNotTaintItsOwnSessionAtPostToolCall(t *testing.T) {
	l := &Loop{SessionKey: memory.NamespacedName{Namespace: "ns-a", Name: "sess-a"}}
	assert.Equal(t, &hooks.ToolReadsDecl{BypassRequesterCheck: true}, l.memoryPoolReadsDecl(meta.WriteDocumentToolName))

	args := `{"resource":"dossier:d-1","name":"lore","text":"new","based_on_revision":0,"summary":"s"}`

	t.Run("success", func(t *testing.T) {
		result := runDocumentTool(t, meta.NewWriteDocument(), newDocumentsTestPool(), args)
		appended, dec := taintAppendedFor(t, meta.WriteDocumentToolName, args, result, false)
		assert.Equal(t, pipeline.Allow, dec.Verdict)
		assert.Empty(t, appended)
		assert.Empty(t, dec.Audit, "nor may it be recorded as an unmapped tool that was floored")
	})

	t.Run("moved on", func(t *testing.T) {
		pool := newDocumentsTestPool()
		pool.seed(t, "lore", "the secret latest text")
		pool.putErr = memory.ErrAppendOnlyConflict
		res, err := meta.NewWriteDocument().Execute(context.Background(), json.RawMessage(args), documentsTestSession(pool))
		require.NoError(t, err)
		require.True(t, res.IsError)
		require.Contains(t, res.Content, "has moved on", "fixture: the conflict path ran")
		require.NotContains(t, res.Content, "the secret latest text",
			"the declaration rests on write_document never returning document text")
		require.NotContains(t, res.Content, "revision 1",
			"nor the latest revision's number, which is for the view_document audience")

		appended, dec := taintAppendedFor(t, meta.WriteDocumentToolName, args, res.Content, true)
		assert.Equal(t, pipeline.Allow, dec.Verdict)
		assert.Empty(t, appended)
	})

	// The audience hook reads the same declaration and has nothing to gate.
	ad := hooks.NewInfoLeakAudience(hooks.InfoLeakAudienceDeps{
		Mode:        "enforcing",
		LookupReads: l.infoLeakAudienceDeps().LookupReads,
	}).Eval(context.Background(), pipeline.Input{
		Point: pipeline.PostToolCall,
		Tool:  &pipeline.ToolCallInfo{Name: meta.WriteDocumentToolName, Args: json.RawMessage(args), Result: `{"resource":"dossier:d-1","name":"lore","revision":1}`},
	})
	assert.Equal(t, pipeline.Decision{}, ad)
}
