package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

// TestBindBrowserActionHandler: browser_action resolves to a pure approve/deny
// that carries nothing else — no grant, no response.
func TestBindBrowserActionHandler(t *testing.T) {
	channelinteractions.ResetBindings()
	t.Cleanup(channelinteractions.ResetBindings)
	BindBrowserActionHandler(nil)

	h, ok := channelinteractions.HandlerFor(categories.BrowserAction)
	require.True(t, ok, "browser_action must have a bound decision handler or the reviewed call waits out its timeout")
	for actionID, want := range map[string]string{"approve": channelevents.OutcomeApproved, "deny": channelevents.OutcomeDenied} {
		out, err := h(context.Background(), channelinteractions.Decision{
			Payload: channelevents.InteractionDecisionPayload{Category: categories.BrowserAction, RequestRef: "req-1", ActionID: actionID},
		})
		require.NoError(t, err)
		assert.Equal(t, want, out.Result, actionID)
		assert.Empty(t, out.Response, "nothing travels with a browser_action decision")
	}
}
