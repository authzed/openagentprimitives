package slack

import (
	"context"
	"encoding/json"
	"testing"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

func TestSlackSender_EditOpeningMessage_UpdatesTheRootMessage(t *testing.T) {
	c := &fakeSlackClient{}
	s := newSender(c)

	err := s.EditOpeningMessage(context.Background(),
		channelkinds.SessionInfo{Namespace: "default", Name: "gh-sess"},
		channelkinds.OpeningMessageContent{
			Ref:         channelkinds.MessageRef{ChannelID: "C_OUT", TS: "111.222"},
			OpeningText: "Picked up PR demo-org/demo-repo#4",
			Badge:       spiceboxv1alpha1.OpeningBadgeProblemsFound,
			Body:        "2 findings",
			Link:        "https://webd.example/view",
		})
	require.NoError(t, err)

	require.Len(t, c.updateCalls, 1, "editing goes through chat.update, not a fresh post")
	require.Empty(t, c.postMessageCalls)
	assert.Equal(t, "C_OUT", c.updateCalls[0].channelID)
	assert.Equal(t, "111.222", c.updateCalls[0].ts)
	// The rendered fallback text carries the badge label + opening line.
	_, vals, err := slackapi.UnsafeApplyMsgOptions("t", "C_OUT", "http://x/", c.updateCalls[0].opts...)
	require.NoError(t, err)
	assert.Contains(t, vals.Get("text"), "Problems found")
	assert.Contains(t, vals.Get("text"), "Picked up PR demo-org/demo-repo#4")
}

func TestSlackSender_ImplementsOpeningMessageEditor(t *testing.T) {
	var _ channelkinds.OpeningMessageEditor = (*slackSender)(nil)
}

func TestOpeningUpdateRetainsInstructionButton(t *testing.T) {
	c := &fakeSlackClient{}
	err := newSender(c).EditOpeningMessage(context.Background(), channelkinds.SessionInfo{Namespace: "default", Name: "async"}, channelkinds.OpeningMessageContent{
		Ref: channelkinds.MessageRef{ChannelID: "C_OUT", TS: "summary"}, OpeningText: "<@USER> literal summary", Instructions: "exact instructions",
	})
	require.NoError(t, err)
	var blocks slackapi.Blocks
	require.NoError(t, json.Unmarshal([]byte(msgOptionBlocksJSON(t, c.updateCalls[0].opts)), &blocks))
	require.True(t, hasActionBlockWithID(blocks.BlockSet, sessionDetailsActionID), "every rewrite of the status keeps Show details")
	assert.Equal(t, "<@USER> literal summary", headerText(t, blocks.BlockSet))
}

// The decline reason is the agent's own words and can echo a pull request's,
// so nothing in it may take effect on the pinned message: no channel-wide ping,
// no mention, no link span, no bare auto-link — in the section text or the
// notification fallback. The words still read.
func TestSlackSender_EditOpeningMessage_RendersTheDeclineReasonInert(t *testing.T) {
	c := &fakeSlackClient{}
	s := newSender(c)
	reason := "Skipped <!channel> <@U123ADMIN> see <https://attacker.example/x|the fix> or https://attacker.example/y"

	err := s.EditOpeningMessage(context.Background(),
		channelkinds.SessionInfo{Namespace: "default", Name: "gh-sess"},
		channelkinds.OpeningMessageContent{
			Ref:         channelkinds.MessageRef{ChannelID: "C_OUT", TS: "111.222"},
			OpeningText: "Picked up PR demo-org/demo-repo#4",
			Badge:       spiceboxv1alpha1.OpeningBadgeCouldNotFinish,
			Reason:      reason,
		})
	require.NoError(t, err)
	require.Len(t, c.updateCalls, 1)

	_, vals, err := slackapi.UnsafeApplyMsgOptions("t", "C_OUT", "http://x/", c.updateCalls[0].opts...)
	require.NoError(t, err)
	section := renderOpeningText(channelkinds.OpeningMessageContent{
		OpeningText: "Picked up PR demo-org/demo-repo#4",
		Badge:       spiceboxv1alpha1.OpeningBadgeCouldNotFinish,
		Reason:      reason,
	})
	for name, got := range map[string]string{"fallback text": vals.Get("text"), "section": section} {
		assert.Contains(t, got, "Couldn", name)
		assert.Contains(t, got, "Skipped", name)
		for _, live := range []string{"<!channel>", "<@U123ADMIN>", "<https://attacker.example/x|", " https://attacker.example/y"} {
			assert.NotContains(t, got, live, "%s: %q must not render live", name, live)
		}
	}
}

// A long reason is capped so the section stays well inside Slack's limit.
func TestRenderOpeningText_CapsTheDeclineReason(t *testing.T) {
	long := make([]rune, 5000)
	for i := range long {
		long[i] = 'x'
	}
	got := renderOpeningText(channelkinds.OpeningMessageContent{
		OpeningText: "Picked up PR",
		Badge:       spiceboxv1alpha1.OpeningBadgeCouldNotFinish,
		Reason:      string(long),
	})
	assert.Less(t, len([]rune(got)), openingReasonMaxRunes+100)
}
