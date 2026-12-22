//go:build e2e

package threadrun

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	bt "github.com/authzed/openagentprimitives/pkg/bronzethread"
	"github.com/authzed/openagentprimitives/pkg/channels/channelsd/pinnededit"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelsd/pinnededit/gates/triggeredidle" // channelsd's own idle-status gate, so Desired derives what channelsd would
	"github.com/authzed/openagentprimitives/test/e2e"
)

// checkPinnedMessage asserts on what a triggered session's pinned opening
// message shows once its round has ended, from both owners of the answer: the
// runner's status.pinnedMessage projection, and channelsd's derivation over the
// whole session (pinnededit.Desired, with the idle-status gates channelsd
// registers). The second is the one that can turn an Idle session's projection
// into "done", which is why reading the projection alone would not do.
//
// Runs after deliverTrigger, which waited for the session's end phase; the
// pre-Idle settle writes the projection before that phase lands.
func checkPinnedMessage(t *testing.T, h *e2e.Harness, b bt.Bundle) {
	t.Helper()
	pa := b.Assert.PinnedMessage
	if pa == nil {
		return
	}
	require.NotNil(t, b.Trigger, "assert.pinnedMessage needs a trigger: only a triggered session has a pinned opening message")

	sessions := h.EventuallySessions(t, b.Trigger.ChannelKey, 1, 30*time.Second)
	sess := &sessions[0]
	require.NotNil(t, sess.Status.PinnedMessage,
		"the runner projected no pinned message; the session had no opening message to keep current")

	if pa.Badge != "" {
		assert.Equal(t, spiceboxv1alpha1.OpeningBadge(pa.Badge), sess.Status.PinnedMessage.Badge,
			"the runner's projection of the round's outcome")
		content, ok := pinnededit.Desired(sess)
		if assert.True(t, ok, "channelsd found no anchored opening message to edit") {
			assert.Equal(t, spiceboxv1alpha1.OpeningBadge(pa.Badge), content.Badge,
				"what channelsd would edit the pinned message to show")
		}
	}
	for _, want := range pa.ReasonContains {
		assert.Contains(t, sess.Status.PinnedMessage.Reason, want,
			"the pinned message must say why the round could not finish")
	}
}
