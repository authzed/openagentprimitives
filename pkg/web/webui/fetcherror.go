package webui

import (
	"errors"
	"net/http"

	"github.com/dustin/go-humanize"

	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
)

// ArtifactFetchFailure picks the status and message for an artifact whose bytes
// could not be loaded. Too large is permanent, so it must not invite the retry
// that retryMessage does.
func ArtifactFetchFailure(err error, retryMessage string) (status int, message string) {
	if errors.Is(err, channelassets.ErrTooLarge) {
		return http.StatusRequestEntityTooLarge,
			"This is over the " + humanize.IBytes(uint64(channelassets.MaxArtifactBytes)) + " limit, so it can't be shown."
	}
	return http.StatusBadGateway, retryMessage
}
