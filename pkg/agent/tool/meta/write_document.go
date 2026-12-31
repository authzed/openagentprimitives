package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
)

// WriteDocumentToolName is the document-revising tool's name, exported for the
// same reason RecordObservationToolName is: the runner's built-in write
// declaration names the tool, and a declaration keyed on a bare string detaches
// silently on a rename.
const WriteDocumentToolName = "write_document"

// NewWriteDocument builds the tool a session calls to write the next revision
// of a named document kept on a resource.
func NewWriteDocument() tool.Tool {
	return &writeDocumentTool{}
}

type writeDocumentTool struct{}

func (*writeDocumentTool) Name() string    { return WriteDocumentToolName }
func (*writeDocumentTool) Kind() tool.Kind { return tool.KindMeta }

// Permission returns the TRIVIAL permission, for the reason
// recordObservationTool.Permission gives: the destination's type varies per
// call, so no static Check can describe it. The write is authorized by the
// memory server's pool gate (a write_document slot grant on the resource) and
// by the PreToolCall information-leakage gate, which PipelineRouted reaches.
func (*writeDocumentTool) Permission() authz.Permission {
	return authz.Permission{StateImpact: authz.Stateless}
}

// PipelineRouted puts the call on the contained dispatch path, where the
// information-leakage gates run. See recordObservationTool.PipelineRouted.
func (*writeDocumentTool) PipelineRouted() bool { return true }

func (*writeDocumentTool) PermissionVariants() []authz.PermissionVariant { return nil }

func (*writeDocumentTool) Description() string {
	return "Write a new revision of a named document kept on a resource, replacing its text. " +
		"`resource` is \"<type>:<id>\", as for record_observation. " +
		"Read the document first and pass the revision you read as `based_on_revision` " +
		"(0 creates a document that does not exist yet); the write becomes the next revision. " +
		"If someone else has written since, the write is refused: " +
		"read the document again and rework your change on top of the revision it returns. " +
		"`text` is the WHOLE document, not a diff. " +
		"Only resources this session holds a document write grant on can be written to."
}

func (*writeDocumentTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"additionalProperties":false,
		"properties":{
			"resource":{
				"type":"string",
				"description":"The resource the document is kept on, as \"<type>:<id>\"."
			},
			"name":{
				"type":"string",
				"description":"The document's name: lowercase letters, digits, '-' and '_', starting with a letter or digit, at most 63 characters."
			},
			"text":{
				"type":"string",
				"description":"The full text of the document at the new revision, at most 256 KiB."
			},
			"based_on_revision":{
				"type":"integer",
				"minimum":0,
				"description":"The revision this text was written from: the revision read_document returned, or 0 to create the document."
			},
			"summary":{
				"type":"string",
				"description":"One line saying what changed in this revision, at most 512 bytes."
			}
		},
		"required":["resource","name","text","based_on_revision","summary"]
	}`)
}

type writeDocumentArgs struct {
	// Resource is read from the top level of the call, as
	// recordObservationArgs.Resource is and for the same reason.
	Resource string `json:"resource"`
	Name     string `json:"name"`
	Text     string `json:"text"`
	// BasedOnRevision is a pointer so an omitted value is told apart from 0:
	// 0 creates a document, and a model that forgot the field must not create
	// one by accident.
	BasedOnRevision *int   `json:"based_on_revision"`
	Summary         string `json:"summary"`
}

func (t *writeDocumentTool) Execute(ctx context.Context, raw json.RawMessage, sess *tool.SessionContext) (tool.Result, error) {
	var a writeDocumentArgs
	if res, ok := tool.ParseArgs(raw, &a, t.Name(), `{"resource":"dossier:d-1","name":"lore","text":"…","based_on_revision":2,"summary":"add the deploy section"}`); !ok {
		return res, nil
	}

	// Every refusal below is composed from fixed text and sizes, never from
	// the text itself: write_document returns no document text, refusals
	// included.
	refuse := func(msg string) (tool.Result, error) {
		return tool.Result{Content: t.Name() + ": " + msg, IsError: true, Trusted: true}, nil
	}
	dest, err := memory.ParseResourceRef(a.Resource)
	if err != nil {
		return refuse(fmt.Sprintf("resource %v", err))
	}
	if err := documentrevision.ValidName(a.Name); err != nil {
		return refuse(err.Error())
	}
	if a.BasedOnRevision == nil {
		return refuse("based_on_revision is required: the revision you read, or 0 to create the document")
	}
	if *a.BasedOnRevision < 0 {
		return refuse("based_on_revision must be 0 or more")
	}
	if strings.TrimSpace(a.Text) == "" {
		return refuse("text must not be empty")
	}
	if len(a.Text) > documentrevision.MaxTextBytes {
		return refuse(fmt.Sprintf("text is %d bytes, over the %d byte limit", len(a.Text), documentrevision.MaxTextBytes))
	}
	if strings.TrimSpace(a.Summary) == "" {
		return refuse("summary must not be empty: say in one line what this revision changes")
	}
	if len(a.Summary) > documentrevision.MaxSummaryBytes {
		return refuse(fmt.Sprintf("summary is %d bytes, over the %d byte limit", len(a.Summary), documentrevision.MaxSummaryBytes))
	}

	if sess == nil || sess.Mem == nil {
		return refuse("memory not available")
	}
	pw, ok := sess.Mem.(memory.PoolWriter)
	if !ok {
		return refuse("this session's memory backend does not support writing into a resource pool")
	}
	dr, ok := sess.Mem.(memory.DocumentReader)
	if !ok {
		return refuse("this session's memory backend does not support reading documents")
	}

	// The author comes from the session, never from an argument. A session
	// that cannot say who it is refuses rather than storing a revision with a
	// hole where its author should be: an auditor reading it later could not
	// tell a missing author from a deliberately anonymous one.
	author := documentrevision.Author{Session: sess.Namespace + "/" + sess.Name, AgentClass: sess.AgentClass}
	if sess.ActingSubject != nil {
		author.Subject = sess.ActingSubject()
	}
	if sess.Namespace == "" || sess.Name == "" || author.AgentClass == "" || author.Subject == "" {
		return refuse("this session has no complete author to record for a revision (session, agent class and acting subject are all required)")
	}

	revision := *a.BasedOnRevision + 1
	entry, err := documentrevision.NewEntry(documentrevision.Content{
		Name:     a.Name,
		Revision: revision,
		Text:     a.Text,
		Summary:  a.Summary,
		Author:   author,
	})
	if err != nil {
		// Every condition NewEntry checks was refused above, so this is a
		// disagreement between the two, not a bad call.
		return tool.Result{Trusted: true}, fmt.Errorf("%s: %w", t.Name(), err)
	}

	sessionScope := memory.Scope{Kind: "session", ID: sess.Namespace + "/" + sess.Name}
	if _, err := pw.PutToPool(ctx, sessionScope, dest, entry); err != nil {
		if documentMovedOn(err) {
			return t.movedOn(ctx, dr, sessionScope, dest, a.Name), nil
		}
		// Trust by provenance, as record_observation decides it.
		return tool.Result{
			Content: fmt.Sprintf("%s: %v", t.Name(), err),
			IsError: true,
			Trusted: platformAuthored(err),
		}, nil
	}

	out, err := json.Marshal(struct {
		Resource string `json:"resource"`
		Name     string `json:"name"`
		Revision int    `json:"revision"`
	}{Resource: dest.ID, Name: a.Name, Revision: revision})
	if err != nil {
		return tool.Result{Trusted: true}, fmt.Errorf("%s: marshal result: %w", t.Name(), err)
	}
	// Trusted: the caller's own validated resource and name, and a number.
	return tool.Result{Content: string(out), Trusted: true}, nil
}

// documentMovedOn reports whether a refused write means the document is no
// longer at the revision the write was based on.
//
// Three shapes mean that, and they differ by path:
//
//   - over HTTP, a stale write (someone else already wrote that revision)
//     arrives as a bare 409: the server's append-only refusal is not a
//     sentinel that crosses the wire;
//   - over HTTP, a write that skips ahead arrives as a 409 rebuilt as
//     documentrevision.ErrDocumentRevisionGap;
//   - in process, Local.Put's own append-only refusal is
//     memory.ErrAppendOnlyConflict.
//
// A 409 on this write means one of the first two: a document revision is the
// only kind this tool writes, and the server answers 409 for nothing else on
// it. TestWriteDocumentRecognisesTheRealServersConflicts drives the real client
// against the real handler so this cannot drift from what the wire carries.
func documentMovedOn(err error) bool {
	if errors.Is(err, documentrevision.ErrDocumentRevisionGap) || errors.Is(err, memory.ErrAppendOnlyConflict) {
		return true
	}
	status, ok := httpclient.StatusCode(err)
	return ok && status == http.StatusConflict
}

// movedOn builds the refusal for a write the document has moved past. It says
// only that: not the latest revision's text, and not its number either.
// write_document is non-tainting because its result brings nothing into the
// session, and a session can hold a write_document slot without being in the
// view_document audience, so how many revisions a document has is for the
// audience to learn, by reading it. The latest revision is looked up only to
// tell a document that moved on from one that does not exist yet, and any
// conflict already says the document exists; the revision itself is dropped
// unread.
func (t *writeDocumentTool) movedOn(ctx context.Context, dr memory.DocumentReader, sessionScope, dest memory.Scope, name string) tool.Result {
	_, found, err := dr.GetDocument(ctx, sessionScope, dest, name, 0)
	if err != nil {
		return tool.Result{
			Content: fmt.Sprintf("%s: %q on %s has moved on, and its latest revision could not be read: %v. Read it again before writing.", t.Name(), name, dest.ID, err),
			IsError: true,
			Trusted: platformAuthored(err),
		}
	}
	if !found {
		// A write ahead of a revision 1 nobody wrote.
		return tool.Result{
			Content: fmt.Sprintf("%s: %q on %s does not exist yet. Write it with based_on_revision 0 to create it.", t.Name(), name, dest.ID),
			IsError: true,
			Trusted: true,
		}
	}
	return tool.Result{
		Content: fmt.Sprintf("%s: %q on %s has moved on since the revision this write was based on. Read it again and base your change on the revision it returns.", t.Name(), name, dest.ID),
		IsError: true,
		Trusted: true,
	}
}
