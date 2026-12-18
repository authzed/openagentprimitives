package httpsrv

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
)

// InteractionScreenshotPath is the write-only route a runner stores the
// redacted page screenshot of one of its interaction requests through:
// POST /interaction-screenshot/{ns}/{sess}?request=<requestRef>, body the PNG.
const InteractionScreenshotPath = "/interaction-screenshot/"

// MaxInteractionScreenshotBytes caps one stored screenshot.
const MaxInteractionScreenshotBytes = 8 << 20

var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// serveInteractionScreenshot stores a screenshot on behalf of the session that
// took it. It is the ONLY way a runner writes one, and it gives the runner the
// narrowest access that works:
//
//   - only that session's own runner token is accepted, for its own {ns}/{sess}
//     — not a bundle scope it can also read, not a component token;
//   - the server chooses the key, under the session's own prefix
//     (artifacts.InteractionScreenshotKey), so the runner can neither name nor
//     overwrite any other object;
//   - nothing is returned but success: no key, ref or render name, and the
//     route has no read side, so the runner cannot read back what it stored;
//   - the server creates the ArtifactRender, owned by the live AgentSession by
//     UID, holding only a reference to the bytes. If that fails the stored
//     bytes are deleted, so nothing is left without an owner to delete it.
//
// The runner holds no artifact-store credential at all.
func (h *handler) serveInteractionScreenshot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := log.FromContext(ctx)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, InteractionScreenshotPath), "/")
	if len(parts) != 2 || validation.IsDNS1123Label(parts[0]) != nil || validation.IsDNS1123Subdomain(parts[1]) != nil {
		http.Error(w, "expected "+InteractionScreenshotPath+"{ns}/{sess}", http.StatusBadRequest)
		return
	}
	ns, sess := parts[0], parts[1]

	token, present := bearerToken(r)
	owner, ok := h.reg.Lookup(token)
	if !present || !ok || owner != (memory.NamespacedName{Namespace: ns, Name: sess}) {
		// A component token, another session's token, or none: the same 401,
		// telling a prober nothing about which.
		w.Header().Set("WWW-Authenticate", `Bearer realm="interaction-screenshot"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	requestRef := r.URL.Query().Get("request")
	if requestRef == "" || len(requestRef) > 256 || strings.ContainsFunc(requestRef, func(c rune) bool { return c < 0x21 || c > 0x7e }) {
		http.Error(w, "a request ref is required", http.StatusBadRequest)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "image/png" {
		http.Error(w, "Content-Type must be image/png", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxInteractionScreenshotBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "screenshot too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if !bytes.HasPrefix(body, pngSignature) {
		http.Error(w, "body is not a PNG", http.StatusBadRequest)
		return
	}

	kv := []any{"session", ns + "/" + sess, "requestRef", requestRef}
	if err := artifacts.StoreInteractionScreenshot(ctx, h.k8sClient, h.artifactStore, ns, sess, requestRef, body); err != nil {
		switch {
		case errors.Is(err, artifacts.ErrInteractionScreenshotNoSession):
			http.Error(w, "session not found", http.StatusNotFound)
		case errors.Is(err, artifacts.ErrInteractionScreenshotExists):
			// Logged: a lost race can also carry a failed delete of this
			// request's now-unowned bytes, which only the log reports.
			logger.Info("interaction screenshot: already stored for this request", append(kv, "err", err.Error())...)
			http.Error(w, "a screenshot is already stored for this request", http.StatusConflict)
		default:
			logger.Info("interaction screenshot: store failed", append(kv, "err", err.Error())...)
			http.Error(w, "store screenshot failed", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
