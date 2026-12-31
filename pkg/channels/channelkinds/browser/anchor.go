package browser

import (
	"fmt"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// Compile-time assertion: Kind must satisfy channelkinds.OutboundAnchorProvider.
var _ channelkinds.OutboundAnchorProvider = (*Kind)(nil)

// OutboundAnchor implements channelkinds.OutboundAnchorProvider, which is what
// lets a browser Channel be the role=output half of an agent nothing human
// starts: its author says the result is read in the session view.
//
// There is no destination to configure. The view reads a session's durable
// record, so nothing is delivered at send time and nothing is lost when nobody
// is connected. The anchor is therefore the Channel itself: every session bound
// to it shares the key, and no inbound ever arrives on it (the view submits on
// the session's INPUT key).
//
// channel_id is set for the same reason slack and fake set it: the outbound
// relay re-reads the Channel from the API server on every envelope of a session
// whose binding lacks one.
func (*Kind) OutboundAnchor(ch *spiceboxv1alpha1.Channel) (string, map[string]string, error) {
	if ch == nil || ch.Name == "" {
		return "", nil, fmt.Errorf("a browser Channel anchors on its own metadata.name, and this one has none")
	}
	return ChannelKey(ch.Namespace, ch.Name), map[string]string{"channel_id": ch.Name}, nil
}
