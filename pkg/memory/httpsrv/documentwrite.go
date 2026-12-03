package httpsrv

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
)

// documentWriteCheckComponent names the server's own read of a pool's
// revisions while it checks a write; see validateDocumentWrite.
const documentWriteCheckComponent = "document-write-check"

// validateDocumentWrite checks a document_revision entry bound for scope. It
// returns an HTTP status and error on refusal, and (0, nil) when the write may
// go on to Local.Put.
//
// A document has no head entry to compare-and-swap. Revision N+1 is a new
// append-only entry at an ID derived from the name and N+1, so "write only if
// unchanged" is "create N+1 only if nobody has", and Local.Put's append-only
// check already decides that atomically: an equivalent entry there is a retry
// and returns the stored one, a different one is ErrAppendOnlyConflict (409).
// What Local.Put cannot know is what makes the ID mean anything, and that is
// checked here, in order:
//
//   - the content is a valid revision (documentrevision.Validate): 400;
//   - e.ID is the ID that content derives. Otherwise revision 3's text could
//     sit at revision 2's ID, and the append-only check would be guarding the
//     wrong slot: 400;
//   - the author names an agent class and an acting subject. Only the session
//     half can be checked against the bearer, but a revision with either of
//     the other two missing is an audit record with a gap, which the tool
//     already refuses to write; the server refuses it too: 400;
//   - the author is the session whose token is writing. Author comes from the
//     session, never from what the body claims, so a revision cannot be
//     attributed to someone else. A caller with no session token (a component
//     token) has no session to be the author and is refused, as is a session
//     mark that is present but empty, which is a wiring bug: 403;
//   - the revision follows an existing one. Latest finds the current revision
//     by assuming revisions run contiguously from 1, so a skipped number would
//     hide every revision after it: 409 wrapping ErrDocumentRevisionGap, the
//     same status as a stale write, because to the writer both mean "the
//     document is not where you thought; read it again".
//
// When e.ID already exists the gap check is skipped and Local.Put decides,
// so a retried write gets the same answer whether or not its predecessor is
// still the latest.
//
// The lookups run as the server (memory.SystemContext), not as the caller. The
// question is what the pool holds, not what this caller may list: a POST mints
// no read approval for the pool, and a per-caller filter on the answer would
// turn someone else's revision 1 into a gap. The caller learns only whether
// the neighbouring revisions exist, which any slot on the resource already lets
// it read.
func (h *handler) validateDocumentWrite(ctx context.Context, scope memory.Scope, e memory.Entry) (int, error) {
	c, err := documentrevision.Decode(e)
	if err != nil {
		return http.StatusBadRequest, err
	}
	if err := documentrevision.Validate(c); err != nil {
		return http.StatusBadRequest, err
	}
	if want := documentrevision.EntryID(c.Name, c.Revision); e.ID != want {
		return http.StatusBadRequest, fmt.Errorf("memory: revision %d of %q belongs at id %q, not %q",
			c.Revision, c.Name, want, e.ID)
	}

	if c.Author.AgentClass == "" || c.Author.Subject == "" {
		return http.StatusBadRequest, fmt.Errorf("memory: revision %d of %q names no agent class or no acting subject",
			c.Revision, c.Name)
	}

	sess, ok := memory.TokenSessionFrom(ctx)
	if !ok || sess.Namespace == "" || sess.Name == "" {
		return http.StatusForbidden, errors.New("memory: a document revision may only be written on a session's own token")
	}
	if writer := sess.Namespace + "/" + sess.Name; c.Author.Session != writer {
		return http.StatusForbidden, fmt.Errorf("memory: revision author %q is not the writing session %q",
			c.Author.Session, writer)
	}

	ids := []string{e.ID}
	prevID := ""
	if c.Revision > 1 {
		prevID = documentrevision.EntryID(c.Name, c.Revision-1)
		ids = append(ids, prevID)
	}
	found, err := documentrevision.LookupIn(h.mem, scope)(memory.SystemContext(ctx, documentWriteCheckComponent), ids)
	if err != nil {
		// A lookup that failed is unknown, not empty: answered as a fault so
		// the client retries, never as a gap.
		return sentinelStatus(err), fmt.Errorf("memory: look up revisions of %q: %w", c.Name, err)
	}
	if _, exists := found[e.ID]; exists || prevID == "" {
		return 0, nil
	}
	if _, exists := found[prevID]; !exists {
		return http.StatusConflict, fmt.Errorf("%w: revision %d of %q needs revision %d, which does not exist",
			documentrevision.ErrDocumentRevisionGap, c.Revision, c.Name, c.Revision-1)
	}
	return 0, nil
}
