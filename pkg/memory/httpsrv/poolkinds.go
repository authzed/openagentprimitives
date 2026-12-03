package httpsrv

import (
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/observation"
	"github.com/authzed/openagentprimitives/pkg/memory/pools"
)

// poolWritableKinds maps each kind that may be POSTed to ?pool= to the pools it
// may be written into.
//
// A resource grants two different writes, and each authorizes exactly one
// kind: write_memory an observation for the pool's view_memory audience,
// write_document a document revision for its view_document audience (see
// pools.Pools). Proving a POST against "any write grant" would let a session
// cleared for one write the other.
//
// A kind absent here cannot be written into a resource pool under any grant.
// That is the fail-closed default for a kind registered later: a pool's
// readers see whatever lands in it, so adding a kind is a decision about that
// audience, made by adding a row.
var poolWritableKinds = map[string]func(pools.Pools) []memory.Scope{
	observation.KindName:      func(p pools.Pools) []memory.Scope { return p.Write },
	documentrevision.KindName: func(p pools.Pools) []memory.Scope { return p.WriteDocument },
}
