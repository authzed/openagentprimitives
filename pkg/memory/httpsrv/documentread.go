package httpsrv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/documentrevision"
)

// readPoolFor resolves the resource pool a document read names with ?pool=,
// and proves the session may read it: the pool must be one of the read pools
// mintPoolApprovals resolved for THIS request, which are exactly the pools it
// minted a ReadMemory approval for. Reading a document needs any slot grant on
// the resource, and any slot grant is what makes a resource a read pool.
//
// Separate from destinationFor rather than a looser mode of it: that one
// decides where a write lands and proves write grants, and a read proof living
// beside it would be one flag away from admitting a write on a read grant.
//
// The proof reads the request's own resolution rather than resolving the
// grants a second time, so "proved" and "approved" cannot disagree: a pool
// this accepts is one the facade's scope door will also admit. When nothing
// was resolved (no pools reader, discovery failed, or a caller that mints no
// pool approvals, such as the channelsd and authzd tokens) the read is
// refused, because a grant set nobody read is unknown, not empty.
//
// ?pool= is required and given once, for the same reasons destinationFor
// requires one value: a second value is not a destination, and an absent one
// cannot fall back to the session scope, where no document lives.
//
// query is ServeHTTP's already-parsed url.Values; see destinationFor.
func (h *handler) readPoolFor(ctx context.Context, query url.Values) (memory.Scope, int, error) {
	vals, named := query["pool"]
	if !named {
		return memory.Scope{}, http.StatusBadRequest,
			errors.New("memory: a document is read from a resource pool; name it with ?pool=<type>:<id>")
	}
	if len(vals) != 1 {
		return memory.Scope{}, http.StatusBadRequest,
			fmt.Errorf("?pool= must be given once, got %d values", len(vals))
	}
	pool, err := memory.ParseResourceRef(vals[0])
	if err != nil {
		return memory.Scope{}, http.StatusBadRequest, fmt.Errorf("?pool= %w", err)
	}
	if h.pools == nil {
		return memory.Scope{}, http.StatusForbidden,
			errors.New("memory: pool reads are not enabled on this server")
	}
	readable, resolved := poolReadScopesResolved(ctx)
	if !resolved {
		return memory.Scope{}, http.StatusForbidden,
			errors.New("memory: this request's read pools could not be resolved")
	}
	for _, s := range readable {
		if s == pool {
			return pool, 0, nil
		}
	}
	return memory.Scope{}, http.StatusForbidden,
		fmt.Errorf("memory: this session holds no slot grant on %s", pool.ID)
}

// documentReadContext is the context a document read's lookups run under: the
// request's own, carrying the ReadMemory approval minted for the pool, with
// the caller dropped.
//
// The caller is dropped because it drives the facade's per-entry filter
// (Authorizer.AuthorizeQuery), and a document read must see every revision.
// Latest finds the current revision by probing revision IDs in order, so a
// revision the filter hid would read as the end of the document and an older
// one would be served as current. That filter checks memory_entry#read, which
// is a session-transcript permission and cannot express what admits a
// document read; the slot grant proved by readPoolFor is that check.
// Everything else stays as the request had it: the scope door still demands
// the minted approval, and the per-kind read door still applies.
func documentReadContext(ctx context.Context) context.Context {
	return memory.WithoutCaller(ctx)
}

// revisionLookup returns a documentrevision.GetFunc over pool.
func (h *handler) revisionLookup(pool memory.Scope) documentrevision.GetFunc {
	return documentrevision.LookupIn(h.mem, pool)
}

// handleGetDocument serves GET /memory/_document/{ns}/{name}?pool=&name=[&revision=]:
// one revision of a named document in a resource pool, the latest when no
// revision is given. A document or revision the pool does not hold answers 404
// with documentrevision.ErrDocumentNotFound, which the client turns into
// "not found" rather than an error.
func (h *handler) handleGetDocument(w http.ResponseWriter, r *http.Request, query url.Values) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pool, status, err := h.readPoolFor(r.Context(), query)
	if err != nil {
		refuseDocumentRead(w, r, status, err)
		return
	}
	name, err := singleParam(query, "name")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := documentrevision.ValidName(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	revision := 0
	if _, given := query["revision"]; given {
		raw, err := singleParam(query, "revision")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		revision, err = strconv.Atoi(raw)
		if err != nil || revision < 1 {
			http.Error(w, fmt.Sprintf("?revision= must be a positive integer, got %q", raw), http.StatusBadRequest)
			return
		}
	}

	ctx := documentReadContext(r.Context())
	get := h.revisionLookup(pool)
	var (
		e     memory.Entry
		found bool
	)
	if revision == 0 {
		e, found, err = documentrevision.Latest(ctx, get, name)
	} else {
		var got map[string]memory.Entry
		id := documentrevision.EntryID(name, revision)
		got, err = get(ctx, []string{id})
		e, found = got[id]
	}
	if err != nil {
		failRequest(w, r, pool, "get document", err)
		return
	}
	if found {
		// An ID carries only 64 bits of the name's hash, so the entry there may
		// be another document's. That is not this document.
		c, derr := documentrevision.Decode(e)
		found = derr == nil && c.Name == name
	}
	if !found {
		notFound := fmt.Errorf("%w: %q in %s", documentrevision.ErrDocumentNotFound, name, pool.ID)
		if revision > 0 {
			notFound = fmt.Errorf("%w: %q has no revision %d in %s", documentrevision.ErrDocumentNotFound, name, revision, pool.ID)
		}
		httpError(w, notFound, sentinelStatus(notFound))
		return
	}
	writeJSON(w, r, http.StatusOK, e)
}

// handleListDocuments serves GET /memory/_documents/{ns}/{name}?pool=: every
// document in a resource pool with its latest revision and that revision's
// time, sorted by name. It carries no text, and it reads none: the query
// projects each revision's text away, so a listing costs a few hundred bytes
// per revision however large the documents are.
func (h *handler) handleListDocuments(w http.ResponseWriter, r *http.Request, query url.Values) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pool, status, err := h.readPoolFor(r.Context(), query)
	if err != nil {
		refuseDocumentRead(w, r, status, err)
		return
	}
	res, err := h.mem.Query(documentReadContext(r.Context()), memory.Query{
		Scope:           pool,
		Kinds:           []string{documentrevision.KindName},
		OmitContentKeys: []string{documentrevision.TextKey},
	})
	if err != nil {
		failRequest(w, r, pool, "list documents", err)
		return
	}
	latest := map[string]memory.DocumentSummary{}
	for _, e := range res.Entries {
		c, err := documentrevision.Decode(e)
		if err != nil {
			// Every stored revision passed validateDocumentWrite, so this is
			// damage, not a caller's mistake. One damaged entry must not hide
			// every other document, so it is logged and left out.
			log.FromContext(r.Context()).Info("memory: skipping an undecodable document revision in a listing",
				"scope", pool.ID, "id", e.ID, "err", err.Error())
			continue
		}
		if cur, ok := latest[c.Name]; !ok || c.Revision > cur.Revision {
			latest[c.Name] = memory.DocumentSummary{Name: c.Name, Revision: c.Revision, CreatedAt: e.CreatedAt}
		}
	}
	out := make([]memory.DocumentSummary, 0, len(latest))
	for _, s := range latest {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, r, http.StatusOK, out)
}

// refuseDocumentRead answers a refused document read and logs it. The message
// names the pool and the reason, never anything read from the pool.
func refuseDocumentRead(w http.ResponseWriter, r *http.Request, status int, err error) {
	log.FromContext(r.Context()).Info("memory: document read refused",
		"path", r.URL.Path, "status", status, "err", err.Error())
	http.Error(w, err.Error(), status)
}

// singleParam returns the one value of a required query parameter.
func singleParam(query url.Values, key string) (string, error) {
	vals := query[key]
	if len(vals) != 1 {
		return "", fmt.Errorf("?%s= must be given once, got %d values", key, len(vals))
	}
	return vals[0], nil
}
