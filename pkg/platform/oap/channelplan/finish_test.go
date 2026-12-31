package channelplan

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/platform/oap"
)

func TestFinishCommand(t *testing.T) {
	cases := []struct {
		name string
		rc   oap.RequiredChannel
		want string
	}{{
		name: "no role, no history: kind, name and namespace only",
		rc:   oap.RequiredChannel{Kind: "slack", Name: " demo-slack "},
		want: "oap channel create --kind slack --name demo-slack --namespace team",
	}, {
		name: "declared role: spelled out",
		rc:   oap.RequiredChannel{Kind: "slack", Name: "demo-slack", Role: "output"},
		want: "oap channel create --kind slack --name demo-slack --namespace team --role output",
	}, {
		name: "declared channel history: --channel-history appended",
		rc:   oap.RequiredChannel{Kind: "slack", Name: "demo-slack", Role: "input", ChannelHistory: true},
		want: "oap channel create --kind slack --name demo-slack --namespace team --role input --channel-history",
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, FinishCommand(tc.rc, "team"))
		})
	}
}

func TestChannelHistoryNotice_OnlyWhenDeclared(t *testing.T) {
	assert.Empty(t, ChannelHistoryNotice(oap.RequiredChannel{Kind: "slack", Name: "demo-slack"}))
	assert.Contains(t, ChannelHistoryNotice(oap.RequiredChannel{Kind: "slack", Name: "demo-slack", ChannelHistory: true}),
		"whole channel's history")
}
