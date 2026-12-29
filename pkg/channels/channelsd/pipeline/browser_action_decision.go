package pipeline

import (
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
)

// BindBrowserActionHandler binds the browser_action decision handler: a pure
// approve/deny with no grant written. The runner lets the one reviewed call run
// on an approve, off the interaction_applied bridge; nothing outlives the
// decision. Standing is checked first by the decision pipe's DecideApprovers
// policy.
func BindBrowserActionHandler(_ *Pipeline) {
	channelinteractions.Bind(categories.BrowserAction, ApprovalDecisionHandler)
}
