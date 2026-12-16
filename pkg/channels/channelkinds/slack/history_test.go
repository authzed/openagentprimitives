package slack

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr/funcr"
	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// fakeHistoryClient is a hand-rolled double for historyClient.
type fakeHistoryClient struct {
	replies []slackapi.Message
	hasMore bool
	cursor  string
	users   map[string]*slackapi.User
	bots    map[string]*slackapi.Bot
	repErr  error
	userErr error
	botErr  error
	lastReq *slackapi.GetConversationRepliesParameters
	botReqs []string // every bots.info lookup, in order — asserts the cache
	// authUserID is the bot user id auth.test reports; empty for a fixture
	// that leaves the bot's own id unresolved.
	authUserID string
	authErr    error
}

// AuthTestContext makes this fake an authTester, which is how the kind learns
// which workspace its token belongs to. Without it resolveInstalledTeamID
// returns "" and every author's email is dropped as untrusted — correct
// behaviour, but the fixture would then describe a bot that never resolved its
// own workspace rather than the ordinary case.
func (f *fakeHistoryClient) AuthTestContext(_ context.Context) (*slackapi.AuthTestResponse, error) {
	if f.authErr != nil {
		return nil, f.authErr
	}
	return &slackapi.AuthTestResponse{TeamID: histTestTeam, UserID: f.authUserID}, nil
}

func (f *fakeHistoryClient) GetConversationRepliesContext(_ context.Context, p *slackapi.GetConversationRepliesParameters) ([]slackapi.Message, bool, string, error) {
	f.lastReq = p
	return f.replies, f.hasMore, f.cursor, f.repErr
}

func (f *fakeHistoryClient) GetUserInfoContext(_ context.Context, user string, _ ...slackapi.GetUserInfoOption) (*slackapi.User, error) {
	if f.userErr != nil {
		return nil, f.userErr
	}
	return f.users[user], nil
}

func (f *fakeHistoryClient) GetConversationHistoryContext(_ context.Context, _ *slackapi.GetConversationHistoryParameters) (*slackapi.GetConversationHistoryResponse, error) {
	return nil, nil
}

func (f *fakeHistoryClient) GetBotInfoContext(_ context.Context, p slackapi.GetBotInfoParameters) (*slackapi.Bot, error) {
	f.botReqs = append(f.botReqs, p.Bot)
	if f.botErr != nil {
		return nil, f.botErr
	}
	return f.bots[p.Bot], nil
}

func histMsg(user, text, ts, botID string) slackapi.Message {
	m := slackapi.Message{}
	m.User = user
	m.Text = text
	m.Timestamp = ts
	m.BotID = botID
	return m
}

// histTestTeam is the workspace the fake bot token belongs to. A fixture user
// must carry it: a profile email is an authorization identity only for a full
// member of the INSTALLED workspace (emailTrusted), so a user with no team is
// a foreign account and correctly yields no email.
const histTestTeam = "T_HIST"

func histUser(id, real, email string) *slackapi.User {
	u := &slackapi.User{ID: id, RealName: real, TeamID: histTestTeam}
	u.Profile.Email = email
	return u
}

func TestReadHistory_MapsMessagesAndResolvesAuthors(t *testing.T) {
	fake := &fakeHistoryClient{
		replies: []slackapi.Message{
			histMsg("U_ALICE", "should we use postgres?", "100.1", ""),
			histMsg("U_BOB", "yes", "100.2", ""),
			histMsg("", "beep boop", "100.3", "B_BOT"), // app message
		},
		hasMore: false,
		users: map[string]*slackapi.User{
			"U_ALICE": histUser("U_ALICE", "Alice Anderson", "alice@example.com"),
			"U_BOB":   histUser("U_BOB", "Bob Brown", "bob@example.com"),
		},
	}
	prev := historyClientFactory
	historyClientFactory = func(_ channelkinds.Deps) historyClient { return fake }
	t.Cleanup(func() { historyClientFactory = prev })

	page, err := (&Kind{}).ReadHistory(context.Background(), channelkinds.Deps{},
		"thread:C123:100.0", channelkinds.ReadHistoryOpts{Limit: 50})
	require.NoError(t, err)
	require.Len(t, page.Messages, 3)

	assert.Equal(t, "U_ALICE", page.Messages[0].AuthorExternalID)
	assert.Equal(t, "Alice Anderson", page.Messages[0].AuthorDisplayName)
	assert.Equal(t, "alice@example.com", page.Messages[0].AuthorEmail)
	assert.Equal(t, "should we use postgres?", page.Messages[0].Text)
	assert.Equal(t, "100.1", page.Messages[0].TS)
	assert.False(t, page.Messages[0].FromApp)

	assert.True(t, page.Messages[2].FromApp, "bot message must be flagged FromApp")
	assert.Empty(t, page.Messages[2].AuthorEmail, "app messages are not user-resolved")

	assert.Equal(t, "C123", fake.lastReq.ChannelID)
	assert.Equal(t, "100.0", fake.lastReq.Timestamp)
}

func TestReadHistory_HonorsCursorBoundsAndHasMore(t *testing.T) {
	fake := &fakeHistoryClient{
		replies: []slackapi.Message{histMsg("U_ALICE", "x", "100.5", "")},
		hasMore: true,
		users:   map[string]*slackapi.User{"U_ALICE": histUser("U_ALICE", "Alice", "a@example.com")},
	}
	prev := historyClientFactory
	historyClientFactory = func(_ channelkinds.Deps) historyClient { return fake }
	t.Cleanup(func() { historyClientFactory = prev })

	page, err := (&Kind{}).ReadHistory(context.Background(), channelkinds.Deps{},
		"thread:C123:100.0", channelkinds.ReadHistoryOpts{AfterTS: "100.4", BeforeTS: "100.9", Limit: 10})
	require.NoError(t, err)
	assert.True(t, page.HasMore)
	assert.Equal(t, "100.4", fake.lastReq.Oldest)
	assert.Equal(t, "100.9", fake.lastReq.Latest)
	assert.Equal(t, 10, fake.lastReq.Limit)
	assert.False(t, fake.lastReq.Inclusive, "cursors are exclusive unless the caller asks otherwise")
}

func TestReadHistory_InclusiveBoundsReachSlack(t *testing.T) {
	fake := &fakeHistoryClient{}
	installHistoryClient(t, fake)

	_, err := (&Kind{}).ReadHistory(context.Background(), channelkinds.Deps{},
		"thread:C123:100.0", channelkinds.ReadHistoryOpts{AfterTS: "100.4", BeforeTS: "100.9", Inclusive: true})
	require.NoError(t, err)
	assert.True(t, fake.lastReq.Inclusive, "a cursor naming the first wanted message must be included")
	assert.Equal(t, "100.4", fake.lastReq.Oldest)
}

// The reader marks an aside by the listener's own rule (addressedElsewhere),
// against the same bot id the listener would hold: the Channel's recorded one
// when there is one, auth.test's when there is not. A reader that disagreed
// with the listener would lose exactly the replies the listener withheld.
func TestReadHistory_MarksAsides(t *testing.T) {
	const bot = "U_BOT"
	slackChannel := func(botUserID string) *spiceboxv1alpha1.Channel {
		return &spiceboxv1alpha1.Channel{Spec: spiceboxv1alpha1.ChannelSpec{
			Kind:  KindName,
			Slack: &spiceboxv1alpha1.SlackChannelConfig{BotUserID: botUserID},
		}}
	}
	cases := []struct {
		name       string
		text       string
		channel    *spiceboxv1alpha1.Channel
		authUserID string
		authErr    error
		want       bool
		// wantUnknown: the read could not judge asides at all, which the page
		// must say rather than leave looking like "no asides here".
		wantUnknown bool
	}{
		{name: "opens with another user's mention: aside", text: "<@U_BOB> can you take this one?", channel: slackChannel(bot), want: true},
		{name: "plain reply: not an aside", text: "what about the second one?", channel: slackChannel(bot)},
		{name: "another user mentioned mid-message: not an aside", text: "loop in <@U_BOB> on this", channel: slackChannel(bot)},
		{name: "opens with another user's mention but names the agent: not an aside", text: "<@U_BOB> ask <@U_BOT>", channel: slackChannel(bot)},
		{name: "opens with a group mention: not an aside", text: "<!subteam^S1> anyone?", channel: slackChannel(bot)},
		{name: "no recorded bot id, auth.test answers: aside", text: "<@U_BOB> can you take this one?", channel: slackChannel(""), authUserID: bot, want: true},
		{name: "no recorded bot id, auth.test names the mentioned user as the bot: not an aside", text: "<@U_BOB> can you take this one?", channel: slackChannel(""), authUserID: "U_BOB"},
		{name: "recorded bot id wins over auth.test: aside", text: "<@U_OTHER> can you take this one?", channel: slackChannel(bot), authUserID: "U_OTHER", want: true},
		{name: "auth.test fails: not marked, and the page says asides could not be judged", text: "<@U_BOB> can you take this one?", channel: slackChannel(""), authErr: errors.New("ratelimited"), wantUnknown: true},
		{name: "auth.test returns no bot user id: not marked, and the page says asides could not be judged", text: "<@U_BOB> can you take this one?", channel: slackChannel(""), wantUnknown: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeHistoryClient{
				replies:    []slackapi.Message{histMsg("U_ALICE", tc.text, "100.5", "")},
				users:      map[string]*slackapi.User{"U_ALICE": histUser("U_ALICE", "Alice", "a@example.com")},
				authUserID: tc.authUserID,
				authErr:    tc.authErr,
			}
			installHistoryClient(t, fake)

			page, err := (&Kind{}).ReadHistory(context.Background(), channelkinds.Deps{Channel: tc.channel},
				"thread:C123:100.0", channelkinds.ReadHistoryOpts{})
			require.NoError(t, err)
			require.Len(t, page.Messages, 1)
			assert.Equal(t, tc.want, page.Messages[0].Aside)
			assert.Equal(t, tc.wantUnknown, page.AsidesUnknown)
			assert.Equal(t, tc.want, addressedElsewhere(originHuman, tc.text, selfBotUserID(context.Background(), channelkinds.Deps{Channel: tc.channel}, fake)),
				"the flag is the listener's rule, not a second one")
		})
	}
}

// A thread longer than one page is read by passing the cursor Slack returned
// back in. Without it a caller could see that more exists (HasMore) and have no
// way to ask for it.
func TestReadHistory_PagesByCursor(t *testing.T) {
	fake := &fakeHistoryClient{
		replies: []slackapi.Message{histMsg("U_ALICE", "hello", "100.5", "")},
		users:   map[string]*slackapi.User{"U_ALICE": histUser("U_ALICE", "Alice", "a@example.com")},
		hasMore: true,
		cursor:  "next-page",
	}
	installHistoryClient(t, fake)

	page, err := (&Kind{}).ReadHistory(context.Background(), channelkinds.Deps{},
		"thread:C123:100.0", channelkinds.ReadHistoryOpts{AfterTS: "100.4", Cursor: "this-page"})
	require.NoError(t, err)

	require.NotNil(t, fake.lastReq)
	assert.Equal(t, "this-page", fake.lastReq.Cursor, "the caller's cursor is sent to conversations.replies")
	assert.Equal(t, "100.4", fake.lastReq.Oldest, "with the same bounds")
	assert.True(t, page.HasMore)
	assert.Equal(t, "next-page", page.NextCursor, "and the next page's cursor is handed back")
}

// The reader is given a reply's text as it stands when read, not as it was
// posted, and Slack does not say what an edited message used to say. So an edit
// can change the answer in either direction, and the "edited" flag is not used
// to second-guess it: an aside whose author only fixed a typo must still come
// back as one.
func TestReadHistory_JudgesAnEditedReplyByItsCurrentText(t *testing.T) {
	cases := []struct {
		name string
		text string // as it reads now, after the edit
		want bool
	}{
		{name: "edited, still opening with someone else's mention: aside", text: "<@U_BOB> can you take this one? (fixed typo)", want: true},
		{name: "edited to open with someone else's mention: marked, though the agent was sent the original", text: "<@U_BOB> actually, over to you", want: true},
		{name: "edited to drop the leading mention: not marked, though the original was withheld", text: "never mind, sorted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := histMsg("U_ALICE", tc.text, "100.5", "")
			m.Edited = &slackapi.Edited{User: "U_ALICE", Timestamp: "100.9"}
			fake := &fakeHistoryClient{
				replies: []slackapi.Message{m},
				users:   map[string]*slackapi.User{"U_ALICE": histUser("U_ALICE", "Alice", "a@example.com")},
			}
			installHistoryClient(t, fake)

			page, err := (&Kind{}).ReadHistory(context.Background(),
				channelkinds.Deps{Channel: &spiceboxv1alpha1.Channel{Spec: spiceboxv1alpha1.ChannelSpec{
					Kind:  KindName,
					Slack: &spiceboxv1alpha1.SlackChannelConfig{BotUserID: "U_BOT"},
				}}},
				"thread:C123:100.0", channelkinds.ReadHistoryOpts{})
			require.NoError(t, err)
			require.Len(t, page.Messages, 1)
			assert.Equal(t, tc.want, page.Messages[0].Aside)
		})
	}
}

// The text alone does not make an aside: the reader flags exactly what the
// listener would have handed over as one, and the listener hands over only a
// person's plain reply. A bot's post that opens with a user mention was either
// delivered as an ordinary message (cross-agent participation on) or ignored
// (off) — it is background in neither case — and a subtype the listener rejects
// outright was never judged at all.
func TestReadHistory_MarksAsAsideOnlyWhatTheListenerHandsOverAsOne(t *testing.T) {
	const (
		bot  = "U_BOT"
		text = "<@U_BOB> can you take this one?"
	)
	cases := []struct {
		name    string
		user    string
		botID   string
		subType string
		want    bool
	}{
		{name: "a person's reply: aside", user: "U_ALICE", want: true},
		{name: "a person's reply carrying a file: aside", user: "U_ALICE", subType: slackapi.MsgSubTypeFileShare, want: true},
		{name: "another agent's post: not an aside", user: "U_PEER", botID: "B_PEER"},
		{name: "a webhook's post with no user: not an aside", botID: "B_HOOK"},
		{name: "a legacy bot_message: not an aside", user: "U_PEER", subType: "bot_message"},
		{name: "the agent's own post: not an aside", user: bot, botID: "B_SELF"},
		{name: "a person's reply also sent to the channel, which the listener rejects: not an aside", user: "U_ALICE", subType: "thread_broadcast"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := histMsg(tc.user, text, "100.5", tc.botID)
			m.SubType = tc.subType
			fake := &fakeHistoryClient{
				replies: []slackapi.Message{m},
				users:   map[string]*slackapi.User{"U_ALICE": histUser("U_ALICE", "Alice", "a@example.com")},
			}
			installHistoryClient(t, fake)

			page, err := (&Kind{}).ReadHistory(context.Background(),
				channelkinds.Deps{Channel: &spiceboxv1alpha1.Channel{Spec: spiceboxv1alpha1.ChannelSpec{
					Kind:  KindName,
					Slack: &spiceboxv1alpha1.SlackChannelConfig{BotUserID: bot},
				}}},
				"thread:C123:100.0", channelkinds.ReadHistoryOpts{})
			require.NoError(t, err)
			require.Len(t, page.Messages, 1)
			assert.Equal(t, tc.want, page.Messages[0].Aside)
		})
	}
}

// TestReadHistory_LogsUserInfoFailure is the no-silent-errors guard for author
// resolution. A users.info failure degrades that message to id-only attribution
// and deliberately never fails the page — but swallowing it leaves an operator
// no way to tell a revoked users:read scope from a workspace where nobody has
// set a display name. Both render as bare user ids in the transcript, and only
// one of them is a problem to fix.
func TestReadHistory_LogsUserInfoFailure(t *testing.T) {
	var mu sync.Mutex
	var logged []string
	capLogger := funcr.New(func(_, args string) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, args)
	}, funcr.Options{})

	fake := &fakeHistoryClient{
		replies: []slackapi.Message{histMsg("U_ALICE", "hi", "100.1", "")},
		userErr: assert.AnError,
	}
	prev := historyClientFactory
	historyClientFactory = func(_ channelkinds.Deps) historyClient { return fake }
	t.Cleanup(func() { historyClientFactory = prev })

	page, err := (&Kind{}).ReadHistory(
		logf.IntoContext(context.Background(), capLogger),
		channelkinds.Deps{}, "thread:C123:100.0", channelkinds.ReadHistoryOpts{Limit: 50})
	require.NoError(t, err, "a users.info failure must never fail the page")
	require.Len(t, page.Messages, 1)
	assert.Empty(t, page.Messages[0].AuthorDisplayName, "degrades to id-only attribution")

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(logged, "\n")
	assert.Contains(t, joined, "U_ALICE", "the log must name the user that failed to resolve")
	assert.Contains(t, strings.ToLower(joined), "users.info", "and must name what failed")
}

// TestReadHistory_LogsBotInfoFailure is the same no-silent-errors guard for the
// bot half. bots.info needs users:read, exactly as users.info does, so a
// workspace whose app was installed without it fails EVERY bot lookup — and
// without a log the only symptom is alerts quietly attributed to raw bot ids
// forever.
func TestReadHistory_LogsBotInfoFailure(t *testing.T) {
	var mu sync.Mutex
	var logged []string
	capLogger := funcr.New(func(_, args string) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, args)
	}, funcr.Options{})

	botOnly := slackapi.Message{}
	botOnly.BotID = "B_ALERTS"
	botOnly.SubType = "bot_message"
	botOnly.Text = "disk full"
	botOnly.Timestamp = "100.1"

	fake := &fakeHistoryClient{replies: []slackapi.Message{botOnly}, botErr: assert.AnError}
	prev := historyClientFactory
	historyClientFactory = func(_ channelkinds.Deps) historyClient { return fake }
	t.Cleanup(func() { historyClientFactory = prev })

	page, err := (&Kind{}).ReadHistory(
		logf.IntoContext(context.Background(), capLogger),
		channelkinds.Deps{}, "thread:C123:100.0", channelkinds.ReadHistoryOpts{Limit: 50})
	require.NoError(t, err, "a bots.info failure must never fail the page")
	require.Len(t, page.Messages, 1)
	assert.Equal(t, "B_ALERTS", page.Messages[0].AuthorDisplayName, "degrades to the bot id")

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(logged, "\n")
	assert.Contains(t, joined, "B_ALERTS", "the log must name the bot that failed to resolve")
	assert.Contains(t, strings.ToLower(joined), "bots.info", "and must name what failed")
}

func TestReadHistory_BadChannelKey(t *testing.T) {
	_, err := (&Kind{}).ReadHistory(context.Background(), channelkinds.Deps{},
		"dm:U123", channelkinds.ReadHistoryOpts{})
	require.Error(t, err)
}
