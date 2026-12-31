package meta

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
)

// ReadDocumentToolName is the document-reading tool's name, exported because
// the runner's built-in read declaration names it.
const ReadDocumentToolName = "read_document"

// NewReadDocument builds the tool a session calls to read a named document
// kept on a resource, at its latest revision or at a given one.
func NewReadDocument() tool.Tool {
	return &readDocumentTool{}
}

type readDocumentTool struct{}

func (*readDocumentTool) Name() string    { return ReadDocumentToolName }
func (*readDocumentTool) Kind() tool.Kind { return tool.KindMeta }

// Permission returns the TRIVIAL permission: the resource's type varies per
// call, as for write_document. The read is authorized by the memory server,
// which serves a pool's documents only to a session holding a slot grant on
// that resource.
func (*readDocumentTool) Permission() authz.Permission {
	return authz.Permission{StateImpact: authz.Stateless}
}

// PipelineRouted puts the call on the contained dispatch path, where the
// information-leakage gate records what reading the document taints the
// session with.
func (*readDocumentTool) PipelineRouted() bool { return true }

func (*readDocumentTool) PermissionVariants() []authz.PermissionVariant { return nil }

func (*readDocumentTool) Description() string {
	return "Read a named document kept on a resource: its text, revision number, when that revision " +
		"was written and its one-line summary. `resource` is \"<type>:<id>\", as for record_observation. " +
		"Omit `revision` for the latest. A document nobody has written yet is reported with " +
		"\"exists\": false rather than as an error. " +
		"Pass the revision you read as write_document's `based_on_revision` when you change it."
}

func (*readDocumentTool) InputSchema() json.RawMessage {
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
				"description":"The document's name."
			},
			"revision":{
				"type":"integer",
				"minimum":1,
				"description":"A specific revision to read. Omit for the latest."
			}
		},
		"required":["resource","name"]
	}`)
}

type readDocumentArgs struct {
	Resource string `json:"resource"`
	Name     string `json:"name"`
	// Revision 0 (or omitted) means the latest, as memory.DocumentReader
	// takes it.
	Revision int `json:"revision"`
}

func (t *readDocumentTool) Execute(ctx context.Context, raw json.RawMessage, sess *tool.SessionContext) (tool.Result, error) {
	var a readDocumentArgs
	if res, ok := tool.ParseArgs(raw, &a, t.Name(), `{"resource":"dossier:d-1","name":"lore"}`); !ok {
		return res, nil
	}
	refuse := func(msg string) (tool.Result, error) {
		return tool.Result{Content: t.Name() + ": " + msg, IsError: true, Trusted: true}, nil
	}
	pool, err := memory.ParseResourceRef(a.Resource)
	if err != nil {
		return refuse(fmt.Sprintf("resource %v", err))
	}
	if err := documentrevision.ValidName(a.Name); err != nil {
		return refuse(err.Error())
	}
	if a.Revision < 0 {
		return refuse("revision must be 1 or more; omit it for the latest")
	}
	dr, res, ok := documentReader(t.Name(), sess)
	if !ok {
		return res, nil
	}

	sessionScope := memory.Scope{Kind: "session", ID: sess.Namespace + "/" + sess.Name}
	e, found, err := dr.GetDocument(ctx, sessionScope, pool, a.Name, a.Revision)
	if err != nil {
		return recallError(t.Name(), err), nil
	}
	if !found {
		return t.missing(pool, a.Name, a.Revision)
	}
	c, err := documentrevision.Decode(e)
	if err != nil {
		return tool.Result{Trusted: true}, fmt.Errorf("%s: %w", t.Name(), err)
	}

	out, err := json.Marshal(struct {
		Resource string `json:"resource"`
		Name     string `json:"name"`
		Revision int    `json:"revision"`
		// Same fixed-width UTC layout query_memory and search_memory emit.
		CreatedAt string `json:"created_at"`
		Summary   string `json:"summary"`
		Text      string `json:"text"`
	}{
		Resource:  pool.ID,
		Name:      c.Name,
		Revision:  c.Revision,
		CreatedAt: e.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		Summary:   c.Summary,
		Text:      c.Text,
	})
	if err != nil {
		return tool.Result{Trusted: true}, fmt.Errorf("%s: marshal result: %w", t.Name(), err)
	}
	// Trusted is deliberately left false: the text and summary were written
	// by whichever session last revised the document, and are relayed
	// verbatim. See search_memory's success return.
	return tool.Result{Content: string(out)}, nil
}

// missing answers a read of a document, or a revision of one, that the pool
// does not hold. Not an error: "nobody has written this yet" is an answer, and
// the model's next step is to write it.
func (t *readDocumentTool) missing(pool memory.Scope, name string, revision int) (tool.Result, error) {
	body := struct {
		Resource string `json:"resource"`
		Name     string `json:"name"`
		Revision int    `json:"revision,omitempty"`
		Exists   bool   `json:"exists"`
		Note     string `json:"note"`
	}{Resource: pool.ID, Name: name, Revision: revision}
	if revision == 0 {
		body.Note = "No document by this name exists on this resource. write_document with based_on_revision 0 creates it."
	} else {
		body.Note = fmt.Sprintf("There is no revision %d of this document. Omit revision to read the latest; if the document does not exist yet, write_document with based_on_revision 0 creates it.", revision)
	}
	out, err := json.Marshal(body)
	if err != nil {
		return tool.Result{Trusted: true}, fmt.Errorf("%s: marshal result: %w", t.Name(), err)
	}
	// Trusted: composed from the caller's own validated arguments.
	return tool.Result{Content: string(out), Trusted: true}, nil
}

// documentReader asserts the document-reading capability out of sess.Mem, as
// record_observation asserts memory.PoolWriter, and answers a readable refusal
// when it is not there.
func documentReader(toolName string, sess *tool.SessionContext) (memory.DocumentReader, tool.Result, bool) {
	if sess == nil || sess.Mem == nil {
		return nil, tool.Result{Content: toolName + ": memory not available", IsError: true, Trusted: true}, false
	}
	dr, ok := sess.Mem.(memory.DocumentReader)
	if !ok {
		return nil, tool.Result{
			Content: toolName + ": this session's memory backend does not support reading documents",
			IsError: true, Trusted: true,
		}, false
	}
	return dr, tool.Result{}, true
}
