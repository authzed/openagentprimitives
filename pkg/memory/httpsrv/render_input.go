package httpsrv

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/dustin/go-humanize"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
)

// renderInputResponse is the body of a successful /render-input upload.
type renderInputResponse struct {
	// Ref goes in the named ArtifactRender's spec.payloadRef.
	Ref string `json:"ref"`
}

// serveRenderInput handles POST /render-input/{ns}/{sess}/{render}: a session
// runner stores the input of an ArtifactRender it is about to create, when the
// bytes are too large to sit inside the CR (the API server refuses an object
// over about 1.5 MiB).
//
// The caller chooses only the render's name. The store key is derived from the
// path by artifactstore.RenderInputKey, and the admission webhook and the
// artifactrender controller both accept a runner's spec.payloadRef only when it
// is that exact key for that render. So an upload can be named by one render
// alone, and a render can name nothing but its own upload.
//
// Auth: a per-session memory token whose PRIMARY session is {ns}/{sess}
// (AuthorizesMutation, not the read-side Authorizes). No system bearer is
// accepted: no component uploads render inputs.
//
// Repeating an upload replaces the same object, so a retry after a lost
// response is safe. One whose render is never created is removed by the
// artifactrender controller's InputSweeper.
//
// Statuses: 401 for a bearer that does not own {ns}/{sess}; 503 while the token
// registry is still warming after an operator restart; 405 non-POST; 400
// malformed path or empty body; 413 over channelassets.MaxArtifactBytes; 500
// store write failure.
func (h *handler) serveRenderInput(w http.ResponseWriter, r *http.Request) {
	// A path that does not split yields no session, which no token owns, so a
	// malformed path is refused as unauthorized before it is called malformed.
	ns, sess, render, pathOK := parseRenderInputPath(r.URL.Path)
	logger := log.FromContext(r.Context()).WithValues("namespace", ns, "session", sess, "render", render)

	// Read before the lookup; see RetryWhileRestoring.
	restoring := h.reg.Restoring()
	token, _ := bearerToken(r)
	if !pathOK || !h.reg.AuthorizesMutation(token, memory.NamespacedName{Namespace: ns, Name: sess}) {
		if tokens.RetryWhileRestoring(w, restoring, "unavailable: token registry still warming after operator restart; retry") {
			return
		}
		logger.Info("render-input: refused an upload from a bearer that does not own this session")
		w.Header().Set("WWW-Authenticate", `Bearer realm="artifact"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// r.URL.Path is decoded, so a %2f arrives as "/"; the three-segment split
	// already rejects that. Validating the name too keeps the key to bytes a
	// real ArtifactRender could be named.
	if errs := validation.IsDNS1123Subdomain(render); len(errs) > 0 {
		http.Error(w, "invalid {render}: "+strings.Join(errs, "; "), http.StatusBadRequest)
		return
	}
	tooLarge := "render input is over the " + humanize.IBytes(uint64(channelassets.MaxArtifactBytes)) + " limit"
	if r.ContentLength > channelassets.MaxArtifactBytes {
		http.Error(w, tooLarge, http.StatusRequestEntityTooLarge)
		return
	}
	if r.ContentLength == 0 {
		http.Error(w, "empty body", http.StatusBadRequest)
		return
	}

	defer r.Body.Close()
	ref, err := h.artifactStore.Put(r.Context(), artifactstore.RenderInputKey(ns, sess, render),
		http.MaxBytesReader(w, r.Body, channelassets.MaxArtifactBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, tooLarge, http.StatusRequestEntityTooLarge)
			return
		}
		logger.Info("render-input: storing the upload failed", "err", err.Error())
		http.Error(w, "storing the upload failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(renderInputResponse{Ref: string(ref)}); err != nil {
		logger.Info("render-input: writing the response failed", "err", err.Error())
	}
}

// parseRenderInputPath splits /render-input/{ns}/{sess}/{render}. ok is false
// unless there are exactly three non-empty segments, and then all are empty.
func parseRenderInputPath(path string) (ns, sess, render string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/render-input/"), "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}
