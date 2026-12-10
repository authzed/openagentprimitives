// Package interactionscreenshot serves the redacted page screenshot of an
// interaction request, and only to someone who could decide that request.
//
// The link (channelevents.InteractionScreenshotURL) names the request — its
// session and request ref — and nothing else: no artifact id, render name or
// token. Holding it grants nothing. Every fetch is checked when it is made:
//
//  1. the requester must be signed in to webd;
//  2. the request must still have its durable record (the parked prompt the
//     decision pipe reads), so a request whose session is gone, or whose record
//     was never written, serves nothing;
//  3. the request must have been raised with this very link, and its category
//     must let it carry private detail (channelinteractions.PrivateScreenshotLink,
//     the rule every surface places the link by), so a request that carried no
//     screenshot, a notice and a broadcast serve nothing;
//  4. the requester must have standing to decide the request, asked with
//     standing.Decider, the decision pipe's own definition. This holds
//     after the request is resolved too: the people who could decide it may
//     still look at what they decided while it is retained, and nobody else
//     ever may.
//
// Every refusal, including a check that could not be answered, is the same
// 404 with the same body and headers as a request for something that does not
// exist, so a response reveals nothing about the request to anyone who may not
// see it: not whether it exists, not its size, not whether a screenshot was
// taken. An anonymous request, which is what a chat client's link preview
// makes, is one of those refusals; the route never redirects to sign-in, so
// the preview gets the same page too. Each refusal is logged with its reason.
//
// A successful response may not be stored by any cache, shared or private.
package interactionscreenshot

import (
	"context"
	"net/http"
	"strconv"

	"github.com/go-logr/logr"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/web/webui"
	"github.com/authzed/openagentprimitives/pkg/web/webui/registry"
)

// Request is what the durable record says about a request.
type Request struct {
	// Payload is the request as it was raised and delivered.
	Payload channelevents.InteractionRequestPayload
	// Resolved reports that the request has been decided or has expired.
	Resolved bool
}

// Deps is what the route needs. internal/cmd/webd implements it.
type Deps interface {
	// Request returns the durable record of a request, or ok=false when there
	// is none.
	Request(ctx context.Context, sess channelevents.SessionRef, requestRef string) (req Request, ok bool, err error)
	// Standing reports whether subject may decide the request: "" means yes,
	// anything else is why not. An error is a check that could not be
	// answered, which refuses.
	Standing(ctx context.Context, sess channelevents.SessionRef, req Request, subject string) (refusal string, err error)
	// Screenshot returns the stored screenshot of the request, or ok=false
	// when none is stored for exactly this session and request.
	Screenshot(ctx context.Context, sess channelevents.SessionRef, requestRef string) (png []byte, ok bool, err error)
	Logger() logr.Logger
}

// UI is the webui component.
type UI struct{}

func init() { registry.Register(UI{}) }

// Name implements webui.WebUI.
func (UI) Name() string { return "interaction-screenshot" }

// Routes implements webui.WebUI. A deps value that is not a Deps serves no
// route, so an unconfigured webd fails closed.
func (UI) Routes(deps webui.Deps) []webui.Route {
	d, ok := deps.(Deps)
	if !ok || d == nil {
		return nil
	}
	return []webui.Route{{
		Pattern: channelevents.InteractionScreenshotPath,
		Origin:  webui.OriginTrusted,
		Auth:    webui.AuthOptional,
		Methods: []string{http.MethodGet, http.MethodHead},
		Handler: Handler(d),
	}}
}

// notFoundBody is the one body every refusal carries.
const notFoundBody = "Not found.\n\nIf you were sent this link to decide a request, sign in to the web console and open it again.\n"

// Handler serves the route; see the package doc.
func Handler(d Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		logger := d.Logger()
		refuse := func(reason string, kv ...any) {
			logger.Info("interaction screenshot: refused; answering not found", append([]any{"reason", reason}, kv...)...)
			writeNotFound(w, r, logger)
		}

		subject := webui.SubjectFromContext(ctx)
		if subject == "" {
			refuse("not signed in")
			return
		}
		sess, requestRef, ok := channelevents.ParseInteractionScreenshotQuery(r.URL.Query())
		if !ok {
			refuse("malformed link", "subject", subject)
			return
		}
		kv := []any{"subject", subject, "session", sess.Namespace + "/" + sess.Name, "requestRef", requestRef}

		req, ok, err := d.Request(ctx, sess, requestRef)
		if err != nil {
			refuse("request record unreadable", append(kv, "err", err.Error())...)
			return
		}
		if !ok {
			refuse("no durable record of the request", kv...)
			return
		}
		// The same rule that decides where a surface may place the link decides
		// whether there is anything here to serve: a request whose category
		// does not let it carry private detail (a notice, a broadcast) has
		// none, whatever its stored payload says.
		if req.Payload.AgentSessionRef != sess || req.Payload.RequestRef != requestRef ||
			channelinteractions.PrivateScreenshotLink(req.Payload) == "" {
			refuse("the request carries no screenshot it may show", kv...)
			return
		}
		refusal, err := d.Standing(ctx, sess, req, subject)
		if err != nil {
			refuse("standing could not be evaluated", append(kv, "err", err.Error())...)
			return
		}
		if refusal != "" {
			refuse("no standing to decide the request", append(kv, "refusal", refusal, "resolved", req.Resolved)...)
			return
		}
		png, ok, err := d.Screenshot(ctx, sess, requestRef)
		if err != nil {
			refuse("screenshot unreadable", append(kv, "err", err.Error())...)
			return
		}
		if !ok {
			refuse("no screenshot stored for the request", kv...)
			return
		}

		h := w.Header()
		privateHeaders(h)
		h.Set("Content-Type", channelevents.ScreenshotMIME)
		h.Set("Content-Length", strconv.Itoa(len(png)))
		h.Set("Content-Disposition", `inline; filename="page.png"`)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		if _, err := w.Write(png); err != nil {
			logger.Info("interaction screenshot: write failed", append(kv, "err", err.Error())...)
		}
	})
}

// privateHeaders are on every response, served or refused: nothing here may
// be stored by a cache, framed, sniffed as another type, or followed by a
// Referer to anywhere.
func privateHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store, private, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
	h.Set("Vary", "Cookie, Authorization")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive, nosnippet")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; sandbox")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
}

func writeNotFound(w http.ResponseWriter, r *http.Request, logger logr.Logger) {
	h := w.Header()
	privateHeaders(h)
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(notFoundBody)))
	w.WriteHeader(http.StatusNotFound)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write([]byte(notFoundBody)); err != nil {
		logger.Info("interaction screenshot: writing the not-found response failed", "err", err.Error())
	}
}
