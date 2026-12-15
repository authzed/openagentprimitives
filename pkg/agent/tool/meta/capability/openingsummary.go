package capability

import (
	"encoding/json"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/outputbind"
)

func init() { Register(&openingSummaryCapability{}) }

// openingSummaryCapability offers update_opening_summary, which lets an agent
// enrich the pinned opening message of a TRIGGERED session. It is gated on the
// session actually having an opening line (outputbind.HasSessionOpening) — so
// a human who starts an agent by typing in Slack, whose session never gets
// one, never sees it. This is a hard constraint, not a default: the tool must
// not exist for a human-started session at all, not merely go unused.
//
// The gate reads the session rather than its input kind on purpose. A kind
// that can describe its triggers (channelkinds.TriggerDescriber) does not
// describe every one of them: a bento Channel with no schedule gets no opening
// line, and neither does a trigger with no separate output to post it on.
// Offering the tool by kind handed those sessions a tool whose every call
// reported "no pinned opening message to update".
type openingSummaryCapability struct{}

func (openingSummaryCapability) Name() string          { return "opening_summary" }
func (openingSummaryCapability) DefaultOn() bool       { return true }
func (openingSummaryCapability) Infrastructural() bool { return false }
func (openingSummaryCapability) ParseConfig(json.RawMessage) (Config, error) {
	return nil, nil
}

func (openingSummaryCapability) Offer(o OfferContext) ([]tool.Tool, *SkipReason) {
	if o.Binding == nil {
		return nil, nil // not channel-attached → no opening message to enrich, not a skip
	}
	if !outputbind.HasSessionOpening(o.Session) {
		return nil, nil // this session was given no opening line → nothing to enrich
	}
	return []tool.Tool{
		meta.NewUpdateOpeningSummary(meta.UpdateOpeningSummaryConfig{LeakageGate: o.Env.LeakageGate}),
	}, nil
}
