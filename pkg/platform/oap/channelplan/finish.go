package channelplan

import (
	"fmt"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/platform/oap"
)

// FinishCommand is the `oap channel create` an operator runs to wire a
// declared channel by hand. Both install clients print it for a channel they
// could not wire, so it is built here once rather than in each.
//
// Every part of the declaration that reaches the Channel past the kind's own
// questions is spelled out, because a paste that cannot express it creates
// something other than what the install would have:
//   - the namespace: a command that silently used a different default would
//     create the Channel where nothing is looking for it;
//   - the role: without it the Channel falls to ChannelSpec.Role's `both`
//     default, which is deliberately not an output-binding candidate;
//   - channel history: without it an agent that answers from a channel's
//     earlier discussion never gets to read it.
//
// The role and history flags are omitted when the declaration does not ask for
// them, matching what the install itself would have created.
func FinishCommand(rc oap.RequiredChannel, namespace string) string {
	cmd := fmt.Sprintf("oap channel create --kind %s --name %s --namespace %s",
		rc.Kind, strings.TrimSpace(rc.Name), namespace)
	if role := strings.TrimSpace(rc.Role); role != "" {
		cmd += " --role " + role
	}
	if rc.ChannelHistory {
		cmd += " --channel-history"
	}
	return cmd
}

// ChannelHistoryNotice is what both install clients show for a channel whose
// declaration turns on whole-channel history reads, or "" when it does not.
// Installing the bundle is the operator's consent to it, so the install has to
// say so before the channel is set up.
func ChannelHistoryNotice(rc oap.RequiredChannel) string {
	if !rc.ChannelHistory {
		return ""
	}
	return "This channel reads the whole channel's history, not only the conversations the agent is part of: anyone who can talk to the agent can ask about earlier discussion in the channel."
}
