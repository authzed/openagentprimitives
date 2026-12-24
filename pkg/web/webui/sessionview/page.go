package sessionview

import (
	"context"
	"net/http"

	"github.com/authzed/openagentprimitives/pkg/web/webui"
)

// widgetProp is one MCP-UI widget in the bootstrap or in a live snapshot.
type widgetProp struct {
	// ArtifactID identifies the persisted widget within this session.
	ArtifactID string `json:"artifactId"`
	// HostURL is an already-minted /mcpui-host address the browser can frame
	// directly: it holds no signing key, so the content-capability token must
	// be minted server-side (shellBuild).
	HostURL string `json:"hostUrl"`
	// Key lets a live widget_offer find the widget it replaces; empty for a
	// widget that is never updated in place.
	Key string `json:"key,omitempty"`
	// LeadPage puts the widget above the conversation.
	LeadPage bool `json:"leadPage,omitempty"`
}

// sessionViewProps is the bootstrap shape the session-view React app consumes.
type sessionViewProps struct {
	// Ns and Name address the session; they are all the client's own live
	// websocket needs, and it re-checks CheckInteract itself before upgrading.
	Ns   string `json:"ns"`
	Name string `json:"name"`
	// SandboxOrigin is the origin widget frames load from; "" means widgets
	// cannot be framed safely and none is offered.
	SandboxOrigin string `json:"sandboxOrigin"`
	// ActiveWidgets are the widgets persisted BEFORE this page loaded; ones
	// recorded after arrive over the socket, in a snapshot or live (live.go).
	ActiveWidgets []widgetProp `json:"activeWidgets"`
}

// shellBuild is the Page.Build for /session-view/{ns}/{name}. It runs after
// the auth middleware (subject via webui.SubjectFromContext) and gates on
// CheckInteract — the ONLY authorization check this page uses, never
// CheckArtifactView/CheckView (deps.go). Failures return a *webui.PageError so
// the framework renders a styled system page.
func shellBuild(d Deps) func(context.Context, *http.Request) (any, webui.PageMeta, error) {
	return func(ctx context.Context, r *http.Request) (any, webui.PageMeta, error) {
		subject := webui.SubjectFromContext(ctx)
		ns := r.PathValue("ns")
		name := r.PathValue("name")

		ok, err := d.CheckInteract(ctx, ns, name, subject)
		if err != nil {
			d.Logger().Error(err, "sessionview page: CheckInteract errored; returning 500",
				"ns", ns, "name", name, "subject", subject)
			return nil, webui.PageMeta{}, &webui.PageError{Status: http.StatusInternalServerError, Kind: "error",
				Title: "Authorization error", Message: "Could not verify access to this session."}
		}
		if !ok {
			return nil, webui.PageMeta{}, &webui.PageError{Status: http.StatusForbidden, Kind: "forbidden",
				Title: "Access denied", Message: "You do not have access to this session."}
		}

		return sessionViewProps{
			Ns:            ns,
			Name:          name,
			SandboxOrigin: sandboxOrigin(d),
			ActiveWidgets: widgetProps(d, ns, name, currentWidgets(ctx, d, ns, name)),
		}, webui.PageMeta{Title: "Session view — " + ns + "/" + name}, nil
	}
}

// sandboxOrigin reduces the configured sandbox base URL to a bare
// "scheme://host" origin, or "" when it is not an http(s) origin. One helper
// for every read of Deps.SandboxBaseURL here, so the URL-minting sinks
// (widgetProps, live.go's mintWidgetOfferHostURL) and the props sink
// cannot disagree about what the sandbox origin is.
//
// Failing closed matters because hostUrl becomes the src of an iframe framing
// MCP-server-authored widget HTML. A non-http(s) base would execute in the
// trusted shell origin, and an EMPTY base — the value `oap install` seeds while
// it manages external access, which webd serves with until the real one lands
// — would build a shell-RELATIVE address and frame the widget in the trusted
// origin, collapsing the two-origin split.
func sandboxOrigin(d Deps) string { return webui.StrictOrigin(d.SandboxBaseURL()) }

// currentWidgets reads status.activeWidgets, for the page's bootstrap and for
// each live snapshot (live.go). A read failure degrades to none (logged) rather
// than failing the whole page: a session-view with no widgets is still fully
// usable, and a snapshot without them leaves those on the page alone.
func currentWidgets(ctx context.Context, d Deps, ns, name string) []WidgetRef {
	widgets, err := d.ActiveWidgets(ctx, ns, name)
	if err != nil {
		d.Logger().Error(err, "sessionview: ActiveWidgets errored; continuing with no widgets",
			"ns", ns, "name", name)
		return nil
	}
	return widgets
}

// widgetProps mints a /mcpui-host URL for each widget. A per-widget mint
// failure skips that widget only. Never nil: JSON "[]", not "null", on the
// client.
func widgetProps(d Deps, ns, name string, widgets []WidgetRef) []widgetProp {
	out := make([]widgetProp, 0, len(widgets))
	if len(widgets) == 0 {
		return out
	}
	base := sandboxOrigin(d)
	if base == "" {
		// No usable sandbox origin: minting anything here would frame widget
		// content in the trusted origin. Degrade to no widgets, the same way
		// an ActiveWidgets read failure does — the page stays usable and the
		// widgets reappear once the origin lands.
		d.Logger().Info("sessionview: sandbox base URL is not an http(s) origin; continuing with no widgets",
			"ns", ns, "name", name, "sandboxBaseURL", d.SandboxBaseURL())
		return out
	}
	for _, w := range widgets {
		ct, err := d.SignWidgetToken(ns, name, w.ArtifactID)
		if err != nil {
			d.Logger().Error(err, "sessionview: SignWidgetToken errored; omitting widget",
				"ns", ns, "name", name, "artifactID", w.ArtifactID)
			continue
		}
		out = append(out, widgetProp{ArtifactID: w.ArtifactID, HostURL: base + "/mcpui-host?ct=" + ct, Key: w.Key, LeadPage: w.LeadPage})
	}
	return out
}
