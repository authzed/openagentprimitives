package runner

import (
	"context"
	"log/slog"

	browsertool "github.com/authzed/openagentprimitives/pkg/agent/tool/browser"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
)

// ScreenshotStore stores the redacted page screenshot taken for one of this
// session's interaction requests. Production is the session's memory client
// (httpclient.Client.PutInteractionScreenshot), which hands the bytes to the
// operator's write-only route: the operator chooses where they go under the
// session's own prefix in the artifact store, records an ArtifactRender
// holding only a reference to them, and returns nothing. The runner holds no
// artifact-store credential and cannot read back what it stored.
type ScreenshotStore interface {
	PutInteractionScreenshot(ctx context.Context, ns, session, requestRef string, png []byte) error
}

// screenshotUnavailableLabel labels the note a browser ask carries in place of
// its screenshot when none could be offered.
const screenshotUnavailableLabel = "Page screenshot"

// captureBrowserScreenshotFn builds the best-effort, fail-closed closure a
// runnerHost's captureScreenshot field carries: capture a redacted screenshot
// via cap, store it as the screenshot of requestRef, and return the
// request-scoped link to put on the interaction payload. On ANY failure it
// returns no link and a short note saying a screenshot is not available, having
// logged why; the ask always goes out.
//
// Nothing is captured when no link could be offered: without webd's external
// URL there is nothing to link to, and without a ScreenshotStore there is
// nowhere to keep it. The image is never carried inline anywhere.
//
// Shared by BOTH places a browser-sourced ask gets published (D-R3): the
// web_host#act acting approval and the login_human_step ask. The captcha
// notice carries none (see browser.HumanStepRequester.Captcha).
func (l *Loop) captureBrowserScreenshotFn(sess channelevents.SessionRef, cap browsertool.BrowserScreenshotCapturer) func(ctx context.Context, requestRef string) (link, unavailable string) {
	return func(ctx context.Context, requestRef string) (string, string) {
		kv := []any{"session", sess.Namespace + "/" + sess.Name, "requestRef", requestRef}
		if l.ScreenshotStore == nil {
			slog.Info("browser screenshot: no screenshot storage on this installation; publishing without one", kv...)
			return "", "Not available: this installation has no storage for screenshots."
		}
		base := ""
		if l.WebdBaseURL != nil {
			base = l.WebdBaseURL()
		}
		link := channelevents.InteractionScreenshotURL(base, sess, requestRef)
		if link == "" {
			slog.Info("browser screenshot: webd's external URL is unknown, so no link can be built; publishing without one", kv...)
			return "", "Not available: the web console's address is not configured."
		}
		png, err := cap.CaptureRedacted(ctx)
		if err != nil {
			slog.Info("browser screenshot: capture failed; publishing without one", append(kv, "err", err.Error())...)
			return "", "Not available: the page could not be captured."
		}
		if err := l.ScreenshotStore.PutInteractionScreenshot(ctx, sess.Namespace, sess.Name, requestRef, png); err != nil {
			slog.Info("browser screenshot: store failed; publishing without one", append(kv, "err", err.Error())...)
			return "", "Not available: the screenshot could not be saved."
		}
		return link, ""
	}
}
