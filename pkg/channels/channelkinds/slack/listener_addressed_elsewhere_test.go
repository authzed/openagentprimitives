package slack

import (
	"context"
	"testing"

	"github.com/slack-go/slack/slackevents"
	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/slack/fakeslack"
)

// threadReplyEvent is the single message.channels delivery Slack makes for a
// reply in a thread that does not mention the bot.
func threadReplyEvent(channelID, userID, threadTS, ts, text string) slackevents.EventsAPIEvent {
	return slackevents.EventsAPIEvent{
		Type: slackevents.CallbackEvent,
		InnerEvent: slackevents.EventsAPIInnerEvent{
			Type: "message",
			Data: &slackevents.MessageEvent{
				Channel:         channelID,
				ChannelType:     "channel",
				User:            userID,
				ThreadTimeStamp: threadTS,
				TimeStamp:       ts,
				Text:            text,
			},
		},
	}
}

// In a thread the agent was brought into directly, every plain reply routes to
// it. A reply that opens by @-mentioning somebody else is one person talking
// to another, and the agent must not take a turn on it.
func TestThreadReply_AddressedToAnotherUserIsNotDelivered(t *testing.T) {
	const (
		channelID = "C01"
		userID    = "U_ALICE"
		threadTS  = "1700000000.000100"
		msgTS     = "1700000000.000200"
	)
	cases := []struct {
		name      string
		text      string
		botUserID string
		want      int
	}{
		{name: "plain reply: delivered", text: "what about the second one?", botUserID: fakeslack.BotUserID, want: 1},
		{name: "opens with another user's mention: not delivered", text: "<@U_BOB> can you take this one?", botUserID: fakeslack.BotUserID, want: 0},
		{name: "leading whitespace before the mention: not delivered", text: "  \n<@U_BOB> can you take this one?", botUserID: fakeslack.BotUserID, want: 0},
		{name: "labelled mention form: not delivered", text: "<@U_BOB|bob> can you take this one?", botUserID: fakeslack.BotUserID, want: 0},
		{name: "another user mentioned mid-message: delivered", text: "loop in <@U_BOB> on this please", botUserID: fakeslack.BotUserID, want: 1},
		{name: "opens with a group mention: delivered", text: "<!subteam^S123|@oncall> anyone around?", botUserID: fakeslack.BotUserID, want: 1},
		{name: "opens with a channel-wide mention: delivered", text: "<!here> heads up", botUserID: fakeslack.BotUserID, want: 1},
		{
			// With no bot id the listener cannot tell its own mention from
			// someone else's, so it must not drop on a leading mention.
			name: "bot id unknown: a leading mention is delivered", text: "<@U_BOB> can you take this one?", botUserID: "", want: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &countingInbound{dec: channelkinds.InboundDecision{
				Outcome: channelkinds.OutcomeRouted,
				Queued:  true, // no status write; keeps the assertion on delivery
			}}
			l := newDedupListener(t, inbound, channelID, threadTS)
			l.botUserID = tc.botUserID

			l.handleEventsAPI(context.Background(), threadReplyEvent(channelID, userID, threadTS, msgTS, tc.text))

			assert.Equal(t, tc.want, inbound.count())
		})
	}
}

func TestLeadingUserMention(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{name: "mention first", text: "<@U123> hi", want: "U123"},
		{name: "mention only", text: "<@U123>", want: "U123"},
		{name: "labelled mention", text: "<@U123|bob> hi", want: "U123"},
		{name: "leading whitespace", text: "\t <@U123> hi", want: "U123"},
		{name: "text first", text: "hi <@U123>", want: ""},
		{name: "unterminated markup", text: "<@U123 hi", want: ""},
		{name: "group mention", text: "<!subteam^S1> hi", want: ""},
		{name: "channel link", text: "<#C123|general> hi", want: ""},
		{name: "empty", text: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, leadingUserMention(tc.text))
		})
	}
}
