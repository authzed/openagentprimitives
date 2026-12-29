package channelevents

import (
	"net/url"
	"strings"
)

// ScreenshotRendererKind and ScreenshotMIME name the ArtifactRenderSpec.Kind
// and MIME type every redacted browser screenshot is stored as —
// pkg/agent/runner/browser_screenshot.go is the sole producer.
//
// Named here rather than spelled as literals in pkg/agent/runner: that
// package is under a structural guard
// (pkg/agent/runner/mime_opinion_guard_test.go) against hardcoded image/MIME
// string literals, because such a literal is normally a SECOND OPINION about
// what a model accepts that pkg/agent/llm/models/models.go should own
// exclusively. This is not that — a screenshot's MIME is a delivery concern,
// never carried to the model — so the fix is the guard's own documented escape
// valve: a named constant in the package that owns the concern.
const (
	// ScreenshotRendererKind matches the registered Kind() of the raster-image
	// renderer (pkg/channels/channelassets/image).
	ScreenshotRendererKind = "image"
	// ScreenshotMIME is the MIME type of the redacted page screenshot PNG.
	ScreenshotMIME = "image/png"
)

// InteractionScreenshotPath is webd's route serving a request's screenshot
// (pkg/web/webui/interactionscreenshot). The link is built and checked here so
// the runner that builds it, the surfaces that place it and the route that
// serves it cannot disagree on its shape.
const InteractionScreenshotPath = "/interaction-screenshot"

// Query parameter names of an interaction screenshot link.
const (
	screenshotSessionParam = "session"
	screenshotRequestParam = "request"
)

// InteractionScreenshotURL builds the screenshot link for one request:
// <base>/interaction-screenshot?request=<requestRef>&session=<ns>/<name>.
// It returns "" when base is empty (webd's external URL is not known yet),
// when base is not an absolute http(s) URL, or when the session or request is
// missing: a caller then ships no link rather than a broken one.
func InteractionScreenshotURL(base string, sess SessionRef, requestRef string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" || sess.Namespace == "" || sess.Name == "" || requestRef == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	// url.Values.Encode sorts by key, so the same request always yields the
	// same link.
	return base + InteractionScreenshotPath + "?" + url.Values{
		screenshotSessionParam: {sess.Namespace + "/" + sess.Name},
		screenshotRequestParam: {requestRef},
	}.Encode()
}

// ParseInteractionScreenshotQuery reads the session and request an
// interaction screenshot link names. ok is false when either is missing or the
// session is not exactly "<namespace>/<name>".
func ParseInteractionScreenshotQuery(q url.Values) (sess SessionRef, requestRef string, ok bool) {
	ns, name, cut := strings.Cut(q.Get(screenshotSessionParam), "/")
	requestRef = q.Get(screenshotRequestParam)
	if !cut || ns == "" || name == "" || strings.Contains(name, "/") || requestRef == "" {
		return SessionRef{}, "", false
	}
	return SessionRef{Namespace: ns, Name: name}, requestRef, true
}

// ScreenshotURLOnWebd reports whether raw is served by webd at base: the same
// scheme and host as webd's own external address. base "" (webd's address is
// unknown) matches nothing.
func ScreenshotURLOnWebd(raw, base string) bool {
	if base == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	b, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || b.Host == "" {
		return false
	}
	return u.Scheme == b.Scheme && strings.EqualFold(u.Host, b.Host)
}

// ScreenshotURLNames reports whether raw is an interaction screenshot link for
// exactly this session and request: an absolute http(s) URL on the screenshot
// path whose query names them. A surface places a link only when this holds,
// so a payload carrying some other URL in the field is not rendered.
func ScreenshotURLNames(raw string, sess SessionRef, requestRef string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return false
	}
	if u.Path != InteractionScreenshotPath && !strings.HasSuffix(u.Path, InteractionScreenshotPath) {
		return false
	}
	gotSess, gotReq, ok := ParseInteractionScreenshotQuery(u.Query())
	return ok && gotSess == sess && gotReq == requestRef
}
