// Package pools answers one question: which resource memory pools may this
// session touch, and in which direction?
//
// It reads SpiceDB and returns memory scopes (package memory, for Scope and
// ResourceScope). It deliberately does NOT import the memory facade — the
// facade's authorizer consults this package, and nothing in package memory
// imports pools back, so there is no cycle between the two. A cycle would
// make either untestable in isolation.
package pools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

// writeMemoryPermission is the slot permission that authorizes writing into a
// resource's pool. The spec requires the write capability to be named write_*
// precisely so it cannot be confused with the audience permission: ComposeSlots
// OWNS the permission line it composes, so a slot pointed at view_memory would
// silently replace the audience definition with the slot expression.
//
// It is one of TWO write permissions a resource can grant a session; the other
// is memory.PermissionWriteDocument. See Pools.
const writeMemoryPermission = "write_memory"

// RelFilter is the subject-scoped relationship read this package needs.
type RelFilter struct {
	SubjectType string
	SubjectID   string
}

// RelationshipReader is the SpiceDB read this package depends on, narrowed to
// what it uses so a test can supply a fake without a container.
type RelationshipReader interface {
	ReadRelationships(ctx context.Context, f RelFilter) ([]authz.Relation, error)
}

// Pools are one session's resource memory pools, split by direction — and the
// write direction split again by WHAT may be written.
//
// There are two write permissions, not one, because appending an observation
// and revising a resource's document are different capabilities with different
// readers: an observation reaches the pool's view_memory audience, a document
// revision its view_document audience. One shared write grant would let a
// session cleared to note facts on a resource rewrite the document people read
// as its account, or the reverse. Each is its own slot_grant_<perm> relation,
// so a grant of one cannot satisfy the other (see ForSession).
type Pools struct {
	// Read pools: every resource the session holds ANY slot on. Reading a pool
	// is disclosure its audience already permits.
	Read []memory.Scope
	// Write pools: only those held under a write_memory slot. Writing is an
	// egress into someone else's pool, so it needs its own grant. A
	// write_document grant does NOT put a resource here.
	Write []memory.Scope
	// WriteDocument pools: only those held under a write_document slot — the
	// resources whose documents this session may revise. A write_memory grant
	// does NOT put a resource here.
	WriteDocument []memory.Scope
}

// AnyWrite is the sorted union of Write and WriteDocument: every resource the
// session may write to in SOME way. It answers "is this pool a write
// destination at all", never "may this particular write happen" — that is a
// question for the one field matching what is being written.
func (p Pools) AnyWrite() []memory.Scope {
	set := make(map[string]memory.Scope, len(p.Write)+len(p.WriteDocument))
	for _, s := range p.Write {
		set[s.ID] = s
	}
	for _, s := range p.WriteDocument {
		set[s.ID] = s
	}
	return sortedScopes(set)
}

// ForSession returns the pools the session may touch.
//
// A slot grant is <type>:<id>#slot_grant_<perm>@agentsession:<ns>/<name>, and
// the relation is PER-PERMISSION. So the read/write asymmetry the spec calls
// for is readable directly off the tuples: any slot_grant_* makes a read pool,
// slot_grant_write_memory makes a write pool, and slot_grant_write_document
// makes a document write pool. Nothing tracks it separately, so nothing can
// drift out of agreement with what was actually granted.
//
// Results are sorted. They become minted approvals and pt-tags, both of which
// must be a pure function of the grant set rather than of SpiceDB's row order.
func ForSession(ctx context.Context, r RelationshipReader, ns, name string) (Pools, error) {
	rels, err := r.ReadRelationships(ctx, RelFilter{
		SubjectType: "agentsession",
		SubjectID:   ns + "/" + name,
	})
	if err != nil {
		return Pools{}, fmt.Errorf("pools: read slot grants for %s/%s: %w", ns, name, err)
	}

	writeRel := authz.SlotGrantRelationName(writeMemoryPermission)
	writeDocumentRel := authz.SlotGrantRelationName(memory.PermissionWriteDocument)
	readSet := map[string]memory.Scope{}
	writeSet := map[string]memory.Scope{}
	writeDocumentSet := map[string]memory.Scope{}

	for _, rel := range rels {
		if !strings.HasPrefix(rel.Relation, authz.SlotGrantRelationPrefix) {
			continue
		}
		scope, err := memory.ResourceScope(rel.ResourceType, rel.ResourceID)
		if err != nil {
			// A grant naming an object this package cannot address is a real
			// finding, not a row to skip silently: it means something wrote a
			// tuple whose object ref cannot become a scope.
			return Pools{}, fmt.Errorf("pools: slot grant on %s:%s is not addressable as a memory scope: %w",
				rel.ResourceType, rel.ResourceID, err)
		}
		readSet[scope.ID] = scope
		switch rel.Relation {
		case writeRel:
			writeSet[scope.ID] = scope
		case writeDocumentRel:
			writeDocumentSet[scope.ID] = scope
		}
	}

	return Pools{
		Read:          sortedScopes(readSet),
		Write:         sortedScopes(writeSet),
		WriteDocument: sortedScopes(writeDocumentSet),
	}, nil
}

func sortedScopes(m map[string]memory.Scope) []memory.Scope {
	if len(m) == 0 {
		return nil
	}
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]memory.Scope, 0, len(ids))
	for _, id := range ids {
		out = append(out, m[id])
	}
	return out
}
