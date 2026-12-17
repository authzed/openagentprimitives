package httpsrv

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/dustin/go-humanize"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
)

// maxUnclaimedRenderInputs is how many uploads one session may hold that no
// ArtifactRender names yet. A runner creates the render right after its upload,
// so an honest one holds about as many as it has tool calls in flight. Without a
// limit, a compromised one could fill the store, which every session shares,
// faster than the hourly sweep empties it. Uploads a render names are not
// counted: a long session may keep many, and they are deleted with their render.
const maxUnclaimedRenderInputs = 16

// maxSessionRenderInputBytes is the most one session's render inputs may hold
// in the store, whether a render names them or not. maxUnclaimedRenderInputs
// alone does not bound the store: a session can create a render for each
// upload, and those are not counted. This counts them. An upload is made only
// for an input over renderinput.InlineMax (256 KiB), and a replaced render's
// input is deleted with it, so an honest session stays well below: the limit
// is room for 25 inputs of channelassets.MaxArtifactBytes each.
const maxSessionRenderInputBytes int64 = 256 << 20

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
// malformed path or empty body; 413 over channelassets.MaxArtifactBytes; 429 over
// maxUnclaimedRenderInputs or maxSessionRenderInputBytes; 500 store or API
// server failure.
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
	defer r.Body.Close()
	body := bufio.NewReader(http.MaxBytesReader(w, r.Body, channelassets.MaxArtifactBytes))
	// Looked at rather than read off Content-Length, which a chunked request
	// does not carry. Any other error comes back from Put below.
	if _, err := body.Peek(1); errors.Is(err, io.EOF) {
		http.Error(w, "empty body", http.StatusBadRequest)
		return
	}

	key := artifactstore.RenderInputKey(ns, sess, render)
	// A chunked request does not say how large it is, so it is held to the
	// most it may be.
	size := r.ContentLength
	if size < 0 {
		size = channelassets.MaxArtifactBytes
	}
	inFlight, done := h.renderUploads.begin(ns+"/"+sess, size)
	defer done()
	refusal, err := h.renderInputsFull(r.Context(), ns, sess, key, inFlight)
	if err != nil {
		logger.Info("render-input: counting the session's uploads failed", "err", err.Error())
		http.Error(w, "counting the session's uploads failed", http.StatusInternalServerError)
		return
	}
	if refusal != "" {
		logger.Info("render-input: refused an upload over the session's limit", "reason", refusal,
			"maxUnclaimed", maxUnclaimedRenderInputs, "maxBytes", maxSessionRenderInputBytes)
		http.Error(w, refusal, http.StatusTooManyRequests)
		return
	}

	ref, err := h.artifactStore.Put(r.Context(), key, body)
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

// renderInputsFull says why storing key would take the session over
// maxSessionRenderInputBytes or maxUnclaimedRenderInputs, or returns "" when it
// would not. inFlight is this upload and those running beside it, whose objects
// the listing may not show yet. An upload that finishes while another is
// counting can be seen both in the listing and in inFlight, which errs toward
// refusing. Replacing an object is not adding one, so key itself is not counted.
func (h *handler) renderInputsFull(ctx context.Context, ns, sess, key string, inFlight uploads) (string, error) {
	var others []artifactstore.Item
	stored := int64(0)
	opts := artifactstore.ListOpts{Prefix: artifactstore.RenderInputKey(ns, sess, "")}
	for {
		items, next, err := h.artifactStore.List(ctx, opts)
		if err != nil {
			return "", fmt.Errorf("list the session's render inputs: %w", err)
		}
		for _, it := range items {
			if it.Key != key {
				others = append(others, it)
				stored += it.Size
			}
		}
		if next == "" {
			break
		}
		opts.Continue = next
	}
	if stored+inFlight.bytes > maxSessionRenderInputBytes {
		return fmt.Sprintf("this session's uploads would hold more than %s; an upload is deleted with the render that uses it",
			humanize.IBytes(uint64(maxSessionRenderInputBytes))), nil
	}

	unclaimed := inFlight.count
	for i, it := range others {
		// Few enough that it no longer matters which are claimed.
		if unclaimed+len(others)-i <= maxUnclaimedRenderInputs {
			return "", nil
		}
		claimed, err := h.renderInputClaimed(ctx, ns, it)
		if err != nil {
			return "", err
		}
		if !claimed {
			unclaimed++
		}
	}
	if unclaimed > maxUnclaimedRenderInputs {
		return fmt.Sprintf("this session already has %d uploads that no render uses; they are cleared within two hours", maxUnclaimedRenderInputs), nil
	}
	return "", nil
}

// renderInputClaimed reports whether the render an upload was stored for exists
// and names it.
func (h *handler) renderInputClaimed(ctx context.Context, ns string, it artifactstore.Item) (bool, error) {
	_, _, render, ok := artifactstore.ParseRenderInputKey(it.Key)
	if !ok || h.k8sClient == nil {
		return false, nil
	}
	var cr spiceboxv1alpha1.ArtifactRender
	if err := h.k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: render}, &cr); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read ArtifactRender %s/%s: %w", ns, render, err)
	}
	return cr.Spec.PayloadRef == string(it.Ref), nil
}

// uploadCounter counts the uploads each session has running, and their bytes,
// so that many sent at once cannot all pass a limit none of them has reached
// yet. One operator replica serves this route, so a count in memory is the
// whole count.
type uploadCounter struct {
	mu      sync.Mutex
	running map[string]uploads
}

// uploads is how many uploads a session has running and how many bytes they
// may store.
type uploads struct {
	count int
	bytes int64
}

// begin counts one upload of up to size bytes for session and returns the
// session's running uploads including it. The caller must call done once the
// upload has been stored or refused.
func (c *uploadCounter) begin(session string, size int64) (running uploads, done func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running == nil {
		c.running = map[string]uploads{}
	}
	u := c.running[session]
	u.count++
	u.bytes += size
	c.running[session] = u
	return u, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		u := c.running[session]
		u.count--
		u.bytes -= size
		if u.count == 0 {
			delete(c.running, session)
			return
		}
		c.running[session] = u
	}
}

// parseRenderInputPath splits /render-input/{ns}/{sess}/{render}. ok is false,
// and every part empty, unless there are exactly three non-empty segments.
func parseRenderInputPath(path string) (ns, sess, render string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/render-input/"), "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}
