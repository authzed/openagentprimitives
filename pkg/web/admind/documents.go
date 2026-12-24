package admind

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
)

const documentsPageSize = 500

// documentsMaxScan bounds the list scan the way memoryMaxScan bounds the
// memory rollup: past it the list is a prefix of the newest revisions and says
// so with truncated. A var only so a test can lower it.
var documentsMaxScan = 20000

// documentHistoryPageSize is how many revisions one history response carries,
// newest first. Each carries its text, up to documentrevision.MaxTextBytes, so
// a page is at most 5 MiB of text however long the history is; older
// revisions are fetched a page at a time with ?before=.
const documentHistoryPageSize = 20

// documentRow is one document on one resource, as the Documents list shows it.
// It carries no text: a revision can be 256 KiB and the list names hundreds.
type documentRow struct {
	Resource  string                  `json:"resource"` // "<type>:<id>"
	Name      string                  `json:"name"`
	Revision  int                     `json:"revision"` // highest revision seen
	UpdatedAt time.Time               `json:"updatedAt"`
	Author    documentrevision.Author `json:"author"` // who wrote that revision
}

type documentsResponse struct {
	Documents []documentRow `json:"documents"`
	Truncated bool          `json:"truncated"`
	// Skipped counts entries that failed to decode and so appear in no row.
	Skipped int `json:"skipped,omitempty"`
}

// documentRevisionRow is one revision of a document, text included.
type documentRevisionRow struct {
	Revision  int                     `json:"revision"`
	CreatedAt time.Time               `json:"createdAt"`
	Summary   string                  `json:"summary"`
	Author    documentrevision.Author `json:"author"`
	Signed    bool                    `json:"signed"` // the stored entry carries provenance
	Text      string                  `json:"text"`
}

// documentResponse is one page of a document's history: the revisions from
// just below ?before= (or from the latest) down, at most
// documentHistoryPageSize of them.
type documentResponse struct {
	Resource string `json:"resource"`
	Name     string `json:"name"`
	// Latest is the document's highest revision, whichever page this is.
	Latest    int                   `json:"latest"`
	Revisions []documentRevisionRow `json:"revisions"` // newest first
	// Skipped counts revisions in this page's range that failed to decode and
	// so are not in Revisions.
	Skipped int `json:"skipped,omitempty"`
	// Missing counts revisions in this page's range that the store does not
	// hold at all, so are not in Revisions either.
	Missing int `json:"missing,omitempty"`
	// NextBefore is the ?before= that fetches the next, older page: the
	// lowest revision this page's range covers. Absent once the page reaches
	// revision 1.
	NextBefore int `json:"nextBefore,omitempty"`
}

// handleDocuments serves GET /admin/v1/documents: every document on every
// resource, one row each with its latest revision and no text. ADMIN-ONLY — a
// bounded cross-scope scan gated on view_audit, which bypasses the per-resource
// view_document audience by design.
func (a *Admind) handleDocuments(w http.ResponseWriter, r *http.Request) {
	ctx := memory.WithSystemApproval(r.Context(), "operator:admind")

	type docKey struct{ resource, name string }
	latest := map[docKey]documentRow{}
	scanned, skipped := 0, 0
	truncated := false
scan:
	for offset := 0; ; offset += documentsPageSize {
		res, err := a.cfg.Mem.QueryAllScopes(ctx, memory.CrossScopeQuery{
			ScopeKind: memory.ScopeKindResource,
			Kinds:     []string{documentrevision.KindName},
			OrderDesc: true, Limit: documentsPageSize, Offset: offset,
			// A row carries no text, so none is read: a page of 500 full
			// revisions could otherwise be 125 MiB of text thrown away.
			OmitContentKeys: []string{documentrevision.TextKey},
		})
		if err != nil {
			a.cfg.Logger.Info("admind: documents query failed", "err", err.Error())
			writeJSONError(w, http.StatusInternalServerError, "documents query failed: "+err.Error())
			return
		}
		for _, e := range res.Entries {
			scanned++
			c, derr := documentrevision.Decode(e)
			if derr != nil {
				skipped++
				a.cfg.Logger.Info("admind: document revision decode failed; skipping",
					"scope", e.Scope.ID, "id", e.ID, "err", derr.Error())
			} else if k := (docKey{e.Scope.ID, c.Name}); c.Revision > latest[k].Revision {
				latest[k] = documentRow{Resource: e.Scope.ID, Name: c.Name, Revision: c.Revision,
					UpdatedAt: e.CreatedAt, Author: c.Author}
			}
			if scanned >= documentsMaxScan {
				a.cfg.Logger.Info("admind: documents scan bound hit; result truncated", "maxScan", documentsMaxScan)
				truncated = true
				break scan
			}
		}
		if len(res.Entries) < documentsPageSize {
			break
		}
	}

	rows := make([]documentRow, 0, len(latest))
	for _, row := range latest {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].UpdatedAt.Equal(rows[j].UpdatedAt) {
			return rows[i].UpdatedAt.After(rows[j].UpdatedAt)
		}
		if rows[i].Resource != rows[j].Resource {
			return rows[i].Resource < rows[j].Resource
		}
		return rows[i].Name < rows[j].Name
	})
	writeJSON(w, http.StatusOK, documentsResponse{Documents: rows, Truncated: truncated, Skipped: skipped})
}

// handleDocument serves GET /admin/v1/documents/{resource}/{name}[?before=N]:
// one page of a document's history, newest revision first, text included.
// Without ?before= the page starts at the latest revision; with it, at N-1.
// Each page is at most documentHistoryPageSize revisions, and NextBefore names
// the next one. {resource} is "<type>:<id>" in a single path segment
// (ResourceScope refuses '/' in either half, so it never needs more than one).
func (a *Admind) handleDocument(w http.ResponseWriter, r *http.Request) {
	ref, name := r.PathValue("resource"), r.PathValue("name")
	scope, err := memory.ParseResourceRef(ref)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad resource: "+err.Error())
		return
	}
	if err := documentrevision.ValidName(name); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad document name: "+err.Error())
		return
	}
	before := 0
	if raw := r.URL.Query().Get("before"); raw != "" {
		before, err = strconv.Atoi(raw)
		if err != nil || before < 2 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("before must be an integer of at least 2, got %q", raw))
			return
		}
	}
	ctx := memory.WithSystemApproval(r.Context(), "operator:admind")

	// Revisions are contiguous from 1 and their IDs are derived from the name,
	// so find the latest and fetch exactly those IDs; scanning the scope's
	// revisions would drag in every other document on the resource.
	get := documentrevision.LookupIn(a.cfg.Mem, scope)
	head, found, err := documentrevision.Latest(ctx, get, name)
	if err != nil {
		a.cfg.Logger.Info("admind: document lookup failed", "resource", scope.ID, "name", name, "err", err.Error())
		writeJSONError(w, http.StatusInternalServerError, "document query failed: "+err.Error())
		return
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "document "+name+" not found on "+scope.ID)
		return
	}
	hc, derr := documentrevision.Decode(head)
	if derr != nil {
		a.cfg.Logger.Info("admind: document revision decode failed", "scope", scope.ID, "id", head.ID, "err", derr.Error())
		writeJSONError(w, http.StatusInternalServerError, "document decode failed: "+derr.Error())
		return
	}
	// The page's range, [lo, hi]. A ?before= past the latest starts at the
	// latest, as a first page does.
	hi := hc.Revision
	if before > 0 && before-1 < hi {
		hi = before - 1
	}
	lo := max(1, hi-documentHistoryPageSize+1)
	ids := make([]string, 0, hi-lo+1)
	for rev := lo; rev <= hi; rev++ {
		ids = append(ids, documentrevision.EntryID(name, rev))
	}
	entries, err := get(ctx, ids)
	if err != nil {
		a.cfg.Logger.Info("admind: document revisions query failed", "resource", scope.ID, "name", name, "err", err.Error())
		writeJSONError(w, http.StatusInternalServerError, "document query failed: "+err.Error())
		return
	}

	resp := documentResponse{Resource: scope.ID, Name: name, Latest: hc.Revision,
		Revisions: make([]documentRevisionRow, 0, len(entries)), Missing: len(ids) - len(entries)}
	if lo > 1 {
		resp.NextBefore = lo
	}
	for _, e := range entries {
		c, derr := documentrevision.Decode(e)
		if derr != nil {
			resp.Skipped++
			a.cfg.Logger.Info("admind: document revision decode failed; skipping",
				"scope", scope.ID, "id", e.ID, "err", derr.Error())
			continue
		}
		resp.Revisions = append(resp.Revisions, documentRevisionRow{
			Revision: c.Revision, CreatedAt: e.CreatedAt, Summary: c.Summary,
			Author: c.Author, Signed: e.Provenance != nil, Text: c.Text,
		})
	}
	sort.Slice(resp.Revisions, func(i, j int) bool { return resp.Revisions[i].Revision > resp.Revisions[j].Revision })
	writeJSON(w, http.StatusOK, resp)
}
