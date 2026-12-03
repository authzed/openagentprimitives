package meta

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

// ListDocumentsToolName is the document-listing tool's name, exported because
// the runner's built-in read declaration names it.
const ListDocumentsToolName = "list_documents"

// NewListDocuments builds the tool a session calls to see which documents a
// resource holds.
func NewListDocuments() tool.Tool {
	return &listDocumentsTool{}
}

type listDocumentsTool struct{}

func (*listDocumentsTool) Name() string    { return ListDocumentsToolName }
func (*listDocumentsTool) Kind() tool.Kind { return tool.KindMeta }

// Permission returns the TRIVIAL permission, for read_document's reason.
func (*listDocumentsTool) Permission() authz.Permission {
	return authz.Permission{StateImpact: authz.Stateless}
}

// PipelineRouted puts the call on the contained dispatch path, as for
// read_document.
func (*listDocumentsTool) PipelineRouted() bool { return true }

func (*listDocumentsTool) PermissionVariants() []authz.PermissionVariant { return nil }

func (*listDocumentsTool) Description() string {
	return "List the documents kept on a resource, each with its latest revision number and when " +
		"that revision was written. `resource` is \"<type>:<id>\", as for record_observation. " +
		"Carries no text; use read_document to read one."
}

func (*listDocumentsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"additionalProperties":false,
		"properties":{
			"resource":{
				"type":"string",
				"description":"The resource whose documents to list, as \"<type>:<id>\"."
			}
		},
		"required":["resource"]
	}`)
}

type listDocumentsArgs struct {
	Resource string `json:"resource"`
}

type listedDocument struct {
	Name      string `json:"name"`
	Revision  int    `json:"revision"`
	CreatedAt string `json:"created_at"`
}

func (t *listDocumentsTool) Execute(ctx context.Context, raw json.RawMessage, sess *tool.SessionContext) (tool.Result, error) {
	var a listDocumentsArgs
	if res, ok := tool.ParseArgs(raw, &a, t.Name(), `{"resource":"dossier:d-1"}`); !ok {
		return res, nil
	}
	pool, err := memory.ParseResourceRef(a.Resource)
	if err != nil {
		return tool.Result{Content: fmt.Sprintf("%s: resource %v", t.Name(), err), IsError: true, Trusted: true}, nil
	}
	dr, res, ok := documentReader(t.Name(), sess)
	if !ok {
		return res, nil
	}

	sessionScope := memory.Scope{Kind: "session", ID: sess.Namespace + "/" + sess.Name}
	docs, err := dr.ListDocuments(ctx, sessionScope, pool)
	if err != nil {
		return recallError(t.Name(), err), nil
	}

	// Never null: an empty resource is an empty list.
	out := make([]listedDocument, 0, len(docs))
	for _, d := range docs {
		out = append(out, listedDocument{
			Name:      d.Name,
			Revision:  d.Revision,
			CreatedAt: d.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	// Ordered here, by name, rather than relayed in whatever order the
	// backend answered: identical calls must encode identically (see
	// determinism_test.go), and a name is unique within a pool.
	slices.SortFunc(out, func(x, y listedDocument) int { return cmp.Compare(x.Name, y.Name) })

	b, err := json.Marshal(struct {
		Resource  string           `json:"resource"`
		Documents []listedDocument `json:"documents"`
	}{Resource: pool.ID, Documents: out})
	if err != nil {
		return tool.Result{Trusted: true}, fmt.Errorf("%s: marshal result: %w", t.Name(), err)
	}
	// Trusted left false: the names were chosen by whichever sessions wrote
	// the documents.
	return tool.Result{Content: string(b)}, nil
}
