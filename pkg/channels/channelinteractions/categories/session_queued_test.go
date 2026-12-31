package categories

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
)

// A session queued for cluster capacity is the system working as designed:
// nobody is blocked on the reader, so it must not wear ToneWaiting's yellow,
// which is reserved for a person waiting on them.
func TestSessionQueuedIsHousekeeping(t *testing.T) {
	c, ok := channelinteractions.Get(SessionQueued)
	require.True(t, ok)
	assert.Equal(t, channelinteractions.ToneHousekeeping, c.Tone)
	assert.False(t, c.Terminal, "the session starts by itself once room frees up")
}
