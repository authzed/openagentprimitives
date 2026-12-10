package chat

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/go-logr/logr"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/browser"
)

// The page screenshot of a browser ask is private detail: only someone who
// could decide the request may even see its link. Every viewer of a session
// shares the chat's frames and history, so the link is taken off everything
// the chat sends — every interaction_request frame (toFrame strips it) and
// every history card (livemirror holds it in TimelineEntry.ScreenshotURL,
// never serialized) — and put back per viewer, only after that viewer's
// standing is checked with the decision pipe's own rule:
//
//   - live: sessionEntry.Emit, after broadcasting the stripped request, checks
//     each attached tab's viewer off the shared goroutine and sends the link
//     to that tab alone, as an interaction_screenshot frame;
//   - history: the transcript handler checks the reading viewer before it
//     returns each card.
//
// Any failure, including a check that could not be answered, shows no link.

// screenshotStandingTimeout bounds one viewer's standing check.
const screenshotStandingTimeout = 15 * time.Second

// screenshotStandingParallelism bounds how many history cards' standing
// checks run at once.
const screenshotStandingParallelism = 8

// interactionScreenshotMsg carries one request's screenshot link to the one tab
// whose viewer may see it.
type interactionScreenshotMsg struct {
	Session    browser.SessionRef `json:"session"`
	RequestRef string             `json:"requestRef"`
	URL        string             `json:"url"`
}

// viewerSink is implemented by a sink that knows who is viewing through it.
// A sink that does not is never sent a link.
type viewerSink interface {
	viewer() string
}

type standingFunc func(ctx context.Context, req channelevents.InteractionRequestPayload, subject string) (string, error)

// viewerScreenshotLink returns req's screenshot link if subject may see it,
// else "". req must carry the link it is asking about.
func viewerScreenshotLink(ctx context.Context, standing standingFunc, req channelevents.InteractionRequestPayload, subject string, logger logr.Logger) string {
	link := channelinteractions.PrivateScreenshotLink(req)
	if link == "" || subject == "" {
		return ""
	}
	if standing == nil {
		logger.Info("chat: no standing check configured; the screenshot link is hidden",
			"requestRef", req.RequestRef)
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, screenshotStandingTimeout)
	defer cancel()
	refusal, err := standing(ctx, req, subject)
	if err != nil {
		logger.Info("chat: screenshot standing could not be evaluated; the link is hidden",
			"requestRef", req.RequestRef, "session", req.AgentSessionRef.Namespace+"/"+req.AgentSessionRef.Name, "err", err.Error())
		return ""
	}
	if refusal != "" {
		return ""
	}
	return link
}

// offerScreenshot checks each attached tab's viewer and sends the link to the
// tabs whose viewer may see it. Each check runs on its own goroutine: Emit is
// called from the relay's shared delivery goroutine, which must never wait on
// an authorization round-trip.
func (e *sessionEntry) offerScreenshot(targets []emitter, req channelevents.InteractionRequestPayload, ref browser.SessionRef) {
	if channelinteractions.PrivateScreenshotLink(req) == "" {
		return
	}
	for _, t := range targets {
		vs, ok := t.(viewerSink)
		if !ok || vs.viewer() == "" {
			continue
		}
		go func(t emitter, viewer string) {
			if link := viewerScreenshotLink(e.lifetime(), e.screenshotStanding, req, viewer, e.logger); link != "" {
				t.Emit(interactionScreenshotMsg{Session: ref, RequestRef: req.RequestRef, URL: link})
			}
		}(t, vs.viewer())
	}
}

// withViewerScreenshots returns items with each interaction card's screenshot
// link restored for the cards subject may decide, and left off the rest.
func withViewerScreenshots(ctx context.Context, d Deps, items []timelineEntry, subject string) []timelineEntry {
	out := make([]timelineEntry, len(items))
	copy(out, items)
	var g errgroup.Group
	g.SetLimit(screenshotStandingParallelism)
	for i := range out {
		if out[i].ScreenshotURL == "" || out[i].InteractionRequest == nil {
			continue
		}
		g.Go(func() error {
			req := *out[i].InteractionRequest
			req.ScreenshotURL = out[i].ScreenshotURL
			if link := viewerScreenshotLink(ctx, d.ScreenshotStanding, req, subject, d.Logger()); link != "" {
				out[i].InteractionRequest = &req
			}
			return nil
		})
	}
	// Every check reports its own failure and hides its link; nothing is
	// returned to wait on.
	_ = g.Wait()
	return out
}

// lifetime is the context work started by the entry runs under.
func (e *sessionEntry) lifetime() context.Context {
	if e.ctx != nil {
		return e.ctx
	}
	return context.Background()
}
