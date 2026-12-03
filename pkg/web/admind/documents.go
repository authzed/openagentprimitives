package admind

import (
	"net/http"
	"sort"
	"time"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
)

const documentsPageSize = 500

// documentsMaxScan bounds the list scan the way memoryMaxScan bounds the
// memory rollup: past it the list is a prefix of the newest revisions and says
// so with truncated. A var only so a test can lower it.
var documentsMaxScan = 20000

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

type documentResponse struct {
	Resource  string                `json:"resource"`
	Name      string                `json:"name"`
	Revisions []documentRevisionRow `json:"revisions"` // newest first
	// Skipped counts revisions that failed to decode and so are not in Revisions.
	Skipped int `json:"skipped,omitempty"`
	// Missing counts revisions between 1 and the latest that the store does not
	// hold at all, so are not in Revisions either.
	Missing int `json:"missing,omitempty"`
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

// handleDocument serves GET /admin/v1/documents/{resource}/{name}: one
// document's full history, newest revision first. {resource} is "<type>:<id>"
// in a single path segment (ResourceScope refuses '/' in either half, so it
// never needs more than one).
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
	ids := make([]string, 0, hc.Revision)
	for rev := 1; rev <= hc.Revision; rev++ {
		ids = append(ids, documentrevision.EntryID(name, rev))
	}
	entries, err := get(ctx, ids)
	if err != nil {
		a.cfg.Logger.Info("admind: document revisions query failed", "resource", scope.ID, "name", name, "err", err.Error())
		writeJSONError(w, http.StatusInternalServerError, "document query failed: "+err.Error())
		return
	}

	resp := documentResponse{Resource: scope.ID, Name: name, Revisions: make([]documentRevisionRow, 0, len(entries)),
		Missing: len(ids) - len(entries)}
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
