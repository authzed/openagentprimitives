package channelinteractions

import "github.com/authzed/openagentprimitives/pkg/channels/channelevents"

// PrivateScreenshotLink returns the screenshot link a surface may place on a
// PRIVATE rendering of request p, or "" when it may place none.
//
// The decision is the category's, read from its declared properties, so no
// surface decides it on its own:
//
//   - a notice never carries one: a notice is addressed to participants, nobody
//     decides it, and so nobody has the standing the link is checked against;
//   - a prompt broadcast to every participant (AudienceParticipants) carries
//     none: it is posted where the whole conversation sees it;
//   - a prompt carries one only when its category's delivery surface is
//     private (SurfaceType.Private): a prompt posted where a whole channel can
//     see it keeps the link for its private step.
//
// The link must also name this very request (channelevents.ScreenshotURLNames),
// so a payload whose field holds any other URL renders nothing.
//
// Only a rendering of the REQUEST may call this. A resolution
// (InteractionAppliedPayload) has no screenshot field at all, so a card edited
// to its verdict loses the link with nothing for a surface to remember to drop.
func PrivateScreenshotLink(p channelevents.InteractionRequestPayload) string {
	if p.ScreenshotURL == "" {
		return ""
	}
	cat, ok := Get(p.Category)
	if !ok || cat.Notice || !cat.Surface.Private() || p.Audience.Scope == channelevents.AudienceParticipants {
		return ""
	}
	if !channelevents.ScreenshotURLNames(p.ScreenshotURL, p.AgentSessionRef, p.RequestRef) {
		return ""
	}
	return p.ScreenshotURL
}
