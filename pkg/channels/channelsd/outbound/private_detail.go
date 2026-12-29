package outbound

import (
	"encoding/json"

	"github.com/go-logr/logr"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
)

// placePrivateDetail removes private detail from an interaction request that
// its category does not let any surface show, before any surface or record
// sees it.
//
// Today that is the screenshot link: channelinteractions.PrivateScreenshotLink
// keeps it only on a prompt addressed to the people who decide it, through a
// category whose delivery surface is private. Deciding it here, once, for
// every channel kind, is what keeps the rule out of each surface: a notice, a
// broadcast to all participants, or a category posted where a channel can see
// it reaches every sender, and the interaction history, with no link at all.
//
// A payload that does not decode is returned unchanged; every sender rejects it
// for the same reason, so it is never rendered.
//
// The link must also be served by webd itself: webdBase is webd's external
// address, and a link on any other scheme or host — or any link at all when
// that address is unknown — is removed here, so no surface or record ever
// carries a link pointing somewhere else.
func placePrivateDetail(env channelevents.Envelope, webdBase func() string, logger logr.Logger) channelevents.Envelope {
	if env.Kind != channelevents.KindInteractionRequest {
		return env
	}
	var pl channelevents.InteractionRequestPayload
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		logger.Info("outbound relay: interaction payload did not decode; private detail left for the sender to refuse",
			"err", err.Error())
		return env
	}
	allowed := channelinteractions.PrivateScreenshotLink(pl)
	if allowed != "" && (webdBase == nil || !channelevents.ScreenshotURLOnWebd(allowed, webdBase())) {
		allowed = ""
	}
	if allowed == pl.ScreenshotURL {
		return env
	}
	pl.ScreenshotURL = allowed
	raw, err := json.Marshal(pl)
	if err != nil {
		// Nothing can be delivered without the link that could also be trusted
		// to have dropped it, so the envelope is not delivered at all.
		logger.Info("outbound relay: re-encoding without the screenshot link failed; dropping the envelope",
			"requestRef", pl.RequestRef, "err", err.Error())
		return channelevents.Envelope{}
	}
	env.Payload = raw
	return env
}
