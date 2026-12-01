package slack

import (
	"context"
	"errors"
	"testing"

	"github.com/slack-go/slack/slackevents"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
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
// to another: it still reaches the pipeline, exactly once, but flagged as an
// aside — and the listener shows the thread nothing for it. Everything else is
// delivered as an ordinary message.
//
// The pipeline double answers Routed-and-not-queued for every row, the decision
// that makes an ordinary reply post the "is starting…" status and stamp the
// requester. That is deliberate: it proves the aside path does neither because
// it has no such step, not because the pipeline happened to say "nothing to do".
func TestThreadReply_AddressedToAnotherUserIsHandedOverAsAnAside(t *testing.T) {
	const (
		channelID = "C01"
		userID    = "U_ALICE"
		threadTS  = "1700000000.000100"
		msgTS     = "1700000000.000200"
		sessName  = "sess-1"
	)
	cases := []struct {
		name      string
		text      string
		botUserID string
		wantAside bool
	}{
		{name: "plain reply: ordinary delivery", text: "what about the second one?", botUserID: fakeslack.BotUserID},
		{name: "opens with another user's mention: aside", text: "<@U_BOB> can you take this one?", botUserID: fakeslack.BotUserID, wantAside: true},
		{name: "leading whitespace before the mention: aside", text: "  \n<@U_BOB> can you take this one?", botUserID: fakeslack.BotUserID, wantAside: true},
		{name: "labelled mention form: aside", text: "<@U_BOB|bob> can you take this one?", botUserID: fakeslack.BotUserID, wantAside: true},
		{name: "another user mentioned mid-message: ordinary delivery", text: "loop in <@U_BOB> on this please", botUserID: fakeslack.BotUserID},
		{name: "opens with a group mention: ordinary delivery", text: "<!subteam^S123|@oncall> anyone around?", botUserID: fakeslack.BotUserID},
		{name: "opens with a channel-wide mention: ordinary delivery", text: "<!here> heads up", botUserID: fakeslack.BotUserID},
		{
			// With no bot id the listener cannot tell its own mention from
			// someone else's, so a leading mention must not make an aside.
			name: "bot id unknown: a leading mention is an ordinary delivery", text: "<@U_BOB> can you take this one?", botUserID: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inbound := &countingInbound{dec: channelkinds.InboundDecision{
				Outcome: channelkinds.OutcomeRouted,
				Session: channelkinds.SessionInfo{Namespace: "default", Name: sessName},
			}}
			l := newDedupListener(t, inbound, channelID, threadTS)
			l.botUserID = tc.botUserID
			slackAPI := fakeslack.New()
			l.api = slackAPI
			_, builder := newTestChannel(t)
			k8s := builder.WithObjects(&spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: sessName},
			}).Build()
			l.deps.K8sClient = k8s

			ev := threadReplyEvent(channelID, userID, threadTS, msgTS, tc.text)
			l.handleEventsAPI(context.Background(), ev)
			// Slack redelivers; the second copy must not be handed over again.
			l.handleEventsAPI(context.Background(), ev)

			require.Equal(t, 1, inbound.count(), "the reply reaches the pipeline exactly once")
			got := inbound.seen[0]
			assert.Equal(t, tc.wantAside, got.Aside)
			assert.Equal(t, "thread:"+channelID+":"+threadTS, got.ChannelKey)
			assert.Equal(t, msgTS, got.External["message_ts"])
			assert.Equal(t, tc.text, got.MessageText)

			_, statusSet := slackAPI.StatusFor(channelID, threadTS)
			var sess spiceboxv1alpha1.AgentSession
			require.NoError(t, k8s.Get(context.Background(),
				client.ObjectKey{Namespace: "default", Name: sessName}, &sess))
			_, stamped := sess.Annotations[LastInboundTSAnnotationKey]

			assert.Equal(t, !tc.wantAside, statusSet, `the "is starting…" status is posted for an ordinary delivery only`)
			assert.Equal(t, !tc.wantAside, stamped, "the requester stamp is written for an ordinary delivery only")
			assert.Empty(t, slackAPI.Messages(channelID), "no message is posted into the thread")
			assert.Empty(t, slackAPI.Ephemerals(channelID), "no ephemeral notice is posted")
			if tc.wantAside {
				assert.Nil(t, got.PreTurnAnnotations, "an aside asks for no pre-turn annotations")
				assert.Empty(t, got.RequesterCanonicalIDAnnotation, "an aside names no requester annotation")
			}
		})
	}
}

// An aside the pipeline could not take must not turn into a notice: nobody
// asked the agent anything, so there is no one to tell.
func TestThreadReply_AsideDeliveryErrorPostsNothing(t *testing.T) {
	const (
		channelID = "C01"
		threadTS  = "1700000000.000100"
	)
	inbound := &countingInbound{
		dec: channelkinds.InboundDecision{Outcome: channelkinds.OutcomeInternalError},
		err: errors.New("pipeline unavailable"),
	}
	l := newDedupListener(t, inbound, channelID, threadTS)
	slackAPI := fakeslack.New()
	l.api = slackAPI

	l.handleEventsAPI(context.Background(),
		threadReplyEvent(channelID, "U_ALICE", threadTS, "1700000000.000200", "<@U_BOB> can you take this one?"))

	require.Equal(t, 1, inbound.count())
	assert.Empty(t, slackAPI.Messages(channelID))
	assert.Empty(t, slackAPI.Ephemerals(channelID))
}

func TestAddressedElsewhere(t *testing.T) {
	const bot = "U_BOT"
	cases := []struct {
		name  string
		text  string
		botID string
		want  bool
	}{
		{name: "opens with another user's mention: aside", text: "<@U_BOB> can you take this one?", botID: bot, want: true},
		{name: "opens with another user's mention, mentions the agent later: not an aside", text: "<@U_BOB> ask <@U_BOT> about it", botID: bot},
		{name: "opens with the agent's mention: not an aside", text: "<@U_BOT> what about this?", botID: bot},
		{name: "mentions another user mid-message: not an aside", text: "loop in <@U_BOB> on this", botID: bot},
		{name: "plain text: not an aside", text: "what about the second one?", botID: bot},
		{name: "opens with a group mention: not an aside", text: "<!subteam^S1> anyone?", botID: bot},
		{name: "agent's id unknown: never an aside", text: "<@U_BOB> can you take this one?", botID: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, addressedElsewhere(tc.text, tc.botID))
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
