package capability

import (
	"encoding/json"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
)

func init() { Register(&documentsCapability{}) }

// documentsCapability is opt-in and contributes read_document, write_document
// and list_documents once a memory backend is wired. It skips (no tools,
// logged SkipReason) when none is.
//
// A capability of its own rather than part of memory: adding the tools there
// would hand a document write tool to every class that already grants memory.
// Being offered the tools is not being able to use them on a resource; that
// still needs a slot grant on it.
type documentsCapability struct{}

func (documentsCapability) Name() string                                { return "documents" }
func (documentsCapability) DefaultOn() bool                             { return false }
func (documentsCapability) Infrastructural() bool                       { return false }
func (documentsCapability) ParseConfig(json.RawMessage) (Config, error) { return nil, nil }

func (documentsCapability) Offer(o OfferContext) ([]tool.Tool, *SkipReason) {
	if !o.Env.MemoryAvailable {
		return nil, &SkipReason{Capability: "documents", Reason: "no memory backend available"}
	}
	return []tool.Tool{meta.NewReadDocument(), meta.NewWriteDocument(), meta.NewListDocuments()}, nil
}
