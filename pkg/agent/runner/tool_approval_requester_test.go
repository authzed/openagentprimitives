package runner

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
)

// slackSubject is the turn Author channelsd resolves for a Slack sender: the
// email canonical when Slack reported a verified address, else the synthetic
// slack:<team>:<id> one. Built with the production encoder so the test cannot
// drift from what a real turn carries.
func slackSubject(t *testing.T, userID, email string) identity.Subject {
	t.Helper()
	s, err := identity.FromExternal(identity.KindSlack, "T1", identity.RawExternalID(userID), identity.Email(email)).
		AllowSynthetic().Subject()
	require.NoError(t, err, "derive a Slack sender's subject")
	return s
}

// requestedByRow builds the tool-approval card the approver reads for a gated
// call from l's current state and returns its "Requested by" row, nil when the
// card has none.
func requestedByRow(t *testing.T, l *Loop) *channelevents.InteractionField {
	t.Helper()
	ask, err := l.buildToolCallApprovalAsk(memory.WithSystemApproval(context.Background(), "test"),
		"do_thing", map[string]any{}, authz.Permission{StateImpact: authz.External}, "tu-1", "because",
		identity.CanonicalFromTrusted("", "test fixture"), false)
	require.NoError(t, err, "buildToolCallApprovalAsk")
	require.NotNil(t, ask)
	for _, f := range publishToolCallCard(t, *ask).Fields {
		if f.Label == "Requested by" {
			return &f
		}
	}
	return nil
}

// assertRequestedBy checks the row's plain value; want "" means no row at all.
func assertRequestedBy(t *testing.T, row *channelevents.InteractionField, want string) {
	t.Helper()
	if want == "" {
		assert.Nil(t, row, "nobody known must mean no row, never a guess")
		return
	}
	require.NotNil(t, row, "the card must name who is asking")
	assert.Equal(t, want, row.Value)
}

// The "Requested by" row names the person ASKING, not the person who started
// the session.
//
// One runner serves a whole multiplayer thread (advanceRequester's doc). When
// Alice starts it and Bob asks for the call, a card reading "Requested by
// @Alice" lends Bob Alice's credibility on a security decision. The requester is
// the current turn's author (lastInboundAuthor), falling back to the session's
// started-by identity only when no speaker is recorded at all. A recorded
// speaker who cannot be named (an agent, a raw passthrough) gets no row: the
// starter did not ask, so naming them would be a guess.
//
// Each row goes from the loop's state, through buildToolCallApprovalAsk, to the
// card the approver reads.
func TestToolApprovalCard_RequesterIsTheCurrentSpeaker(t *testing.T) {
	aliceStarted := map[string]string{
		spiceboxv1alpha1.AnnotationStartedByExternalID: "U_ALICE",
		spiceboxv1alpha1.AnnotationStartedByEmail:      "alice@corp.example",
	}

	cases := []struct {
		name        string
		annotations map[string]string
		speaker     func(t *testing.T) identity.Subject
		// authorless: the newest drained turn had no Author (a notice).
		authorless bool
		// wantValue is the row's plain fallback; "" means no row at all.
		wantValue string
		// wantSubject is the identity Slack resolves the mention from; empty
		// when the row comes from the started-by fallback (no subject).
		wantSubject func(t *testing.T) identity.Subject
	}{
		{
			name:        "shared thread, Alice started it, Bob is asking: the card names Bob",
			annotations: aliceStarted,
			speaker:     func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "bob@corp.example") },
			wantValue:   "bob@corp.example",
			wantSubject: func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "bob@corp.example") },
		},
		{
			name:        "shared thread, Bob has no verified email: the card still names Bob, by Slack id",
			annotations: aliceStarted,
			speaker:     func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "") },
			wantValue:   "U_BOB",
			wantSubject: func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "") },
		},
		{
			name:        "single-participant session: the speaker is the starter, named by email",
			annotations: aliceStarted,
			speaker:     func(t *testing.T) identity.Subject { return slackSubject(t, "U_ALICE", "alice@corp.example") },
			wantValue:   "alice@corp.example",
			wantSubject: func(t *testing.T) identity.Subject { return slackSubject(t, "U_ALICE", "alice@corp.example") },
		},
		{
			name:        "a notice woke the agent after Bob spoke: no Requested by row, neither Bob nor the starter",
			annotations: aliceStarted,
			speaker:     func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "bob@corp.example") },
			authorless:  true,
		},
		{
			name:        "no inbound turn recorded at all (first turn had no Author): the started-by pair, named by email",
			annotations: aliceStarted,
			wantValue:   "alice@corp.example",
		},
		{
			name:        "speaker is not a user (an agent-authored turn): no Requested by row, never the starter",
			annotations: aliceStarted,
			speaker:     func(*testing.T) identity.Subject { return "agentsession:ns/child" },
		},
		{
			name:        "speaker is a raw passthrough, not a platform canonical: no Requested by row, never the starter",
			annotations: aliceStarted,
			speaker:     func(*testing.T) identity.Subject { return "user:dana@example.com" },
		},
		{
			name: "no identity at all (kubectl-started): no Requested by row",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := loopWithConsolidatedTimeout(t)
			l.Tools = []tool.Tool{&csFakeTool{name: "do_thing"}}
			l.ChannelKind = "slack"
			l.AgentSession = &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations}}
			if tc.speaker != nil {
				l.lastInboundAuthor = tc.speaker(t)
			}
			l.lastInboundAuthorless = tc.authorless

			row := requestedByRow(t, l)
			assertRequestedBy(t, row, tc.wantValue)
			if tc.wantValue == "" {
				return
			}
			require.Len(t, row.Mentions, 1)
			assert.Equal(t, identity.KindSlack, row.Mentions[0].Kind, "the session's human channel kind, for the surface to resolve")
			if tc.wantSubject != nil {
				assert.Equal(t, tc.wantSubject(t), row.Mentions[0].Subject,
					"the mention resolves from the speaker's own canonical subject")
			}
		})
	}
}

// The speaker state the card reads must come out the same whether the runner
// drained the turns itself or was restarted after they were drained.
//
// Each row drives a real drainInbox over an in-memory transcript (turn 0, then
// one inbox turn at a time, a nil author being a notice nobody sent), then
// rebuilds the state the way a resumed Run does, from the transcript alone, and
// requires the two to agree. The approval card a resumed runner then draws is
// checked against the row's expected requester, so "Alice started it, Bob asked,
// the runner was evicted" names Bob, not the starter.
func TestToolApprovalCard_RequesterSurvivesRestartAndNotices(t *testing.T) {
	aliceStarted := map[string]string{
		spiceboxv1alpha1.AnnotationStartedByExternalID: "U_ALICE",
		spiceboxv1alpha1.AnnotationStartedByEmail:      "alice@corp.example",
	}
	alice := func(t *testing.T) identity.Subject { return slackSubject(t, "U_ALICE", "alice@corp.example") }
	bob := func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "bob@corp.example") }
	carol := func(t *testing.T) identity.Subject { return slackSubject(t, "U_CAROL", "carol@corp.example") }
	notice := func(*testing.T) identity.Subject { return "" }

	cases := []struct {
		name  string
		turn0 func(t *testing.T) identity.Subject
		inbox []func(t *testing.T) identity.Subject
		// wantValue is the resumed card's row; "" means no row.
		wantValue string
	}{
		{name: "Alice started, Bob asked, then a restart: the card names Bob", turn0: alice, inbox: []func(*testing.T) identity.Subject{bob}, wantValue: "bob@corp.example"},
		{name: "Bob, then Carol drained in order: the newest speaker, Carol", turn0: alice, inbox: []func(*testing.T) identity.Subject{bob, carol}, wantValue: "carol@corp.example"},
		{name: "Bob spoke, then a notice woke the agent: no row", turn0: alice, inbox: []func(*testing.T) identity.Subject{bob, notice}},
		{name: "a notice, then Bob spoke: Bob again", turn0: alice, inbox: []func(*testing.T) identity.Subject{notice, bob}, wantValue: "bob@corp.example"},
		{name: "only the starter's first turn: the starter", turn0: alice, wantValue: "alice@corp.example"},
		{name: "authorless first turn, nothing drained: the started-by pair", wantValue: "alice@corp.example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			live := newDrainLoop(t)
			first := drainTextTurn(0, "user", "start")
			if tc.turn0 != nil {
				first.Author = tc.turn0(t)
				// Run's turn-0 placement, which never passes through drainInbox.
				live.lastInboundAuthor = first.Author
			}
			require.NoError(t, live.Memory.Append(ctx, first))
			next := 1
			for _, author := range tc.inbox {
				in := drainTextTurn(next, "inbox", "hello")
				in.Author = author(t)
				require.NoError(t, live.Memory.Append(ctx, in))
				var err error
				_, next, err = live.drainInbox(ctx, next)
				require.NoError(t, err, "drainInbox")
			}

			prior, err := live.Memory.ReadAll(ctx)
			require.NoError(t, err, "ReadAll")
			author, authorless := lastInboundSpeaker(prior)
			assert.Equal(t, live.lastInboundAuthor, author, "resumed speaker matches what the live runner held")
			assert.Equal(t, live.lastInboundAuthorless, authorless, "resumed authorless flag matches the live runner")

			resumed := loopWithConsolidatedTimeout(t)
			resumed.Tools = []tool.Tool{&csFakeTool{name: "do_thing"}}
			resumed.ChannelKind = "slack"
			resumed.AgentSession = &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Annotations: aliceStarted}}
			resumed.lastInboundAuthor, resumed.lastInboundAuthorless = author, authorless
			assertRequestedBy(t, requestedByRow(t, resumed), tc.wantValue)
		})
	}
}

// A speaker who cannot be named gets no row, and says why so the caller can
// log it: a card with no requester is otherwise invisible to an operator.
func TestSpeakerRequesterIdentity_ReportsWhyNoRow(t *testing.T) {
	malformed := identity.Subject("user:" + base64.RawURLEncoding.EncodeToString([]byte("slack:T1")))
	cases := []struct {
		name       string
		author     identity.Subject
		wantReason string
	}{
		{name: "agent-authored turn: not a user subject", author: "agentsession:ns/child", wantReason: "not a user subject"},
		{name: "raw passthrough: not a platform-encoded canonical", author: "user:dana@example.com", wantReason: "not a platform-encoded canonical"},
		{name: "two-part synthetic: malformed", author: malformed, wantReason: "malformed synthetic canonical"},
		{name: "a real Slack sender: addressable, no reason", author: slackSubject(t, "U_BOB", ""), wantReason: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, reason := speakerRequesterIdentity(tc.author, identity.KindSlack)
			assert.Equal(t, tc.wantReason, reason)
			if tc.wantReason != "" {
				assert.Equal(t, channelevents.ExternalIdentity{}, id, "an unnamed speaker yields the zero identity")
			}
		})
	}
}

// "Nobody asked" is decided per drained BATCH, not per turn: the agent answers
// everything one drainInbox placed at once, so a notice queued behind Bob's
// message must not erase that Bob asked.
//
// The replay a resumed runner does (lastInboundSpeaker) cannot see batch
// boundaries, so it decides from the newest turn alone. The rows pin that the
// two only ever disagree toward naming nobody, never toward naming someone the
// live runner would not.
func TestToolApprovalCard_RequesterIsDecidedPerDrainedBatch(t *testing.T) {
	aliceStarted := map[string]string{
		spiceboxv1alpha1.AnnotationStartedByExternalID: "U_ALICE",
		spiceboxv1alpha1.AnnotationStartedByEmail:      "alice@corp.example",
	}
	alice := func(t *testing.T) identity.Subject { return slackSubject(t, "U_ALICE", "alice@corp.example") }
	bob := func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "bob@corp.example") }
	notice := func(*testing.T) identity.Subject { return "" }

	cases := []struct {
		name string
		// batches are drained one drainInbox call each, in order.
		batches [][]func(t *testing.T) identity.Subject
		// wantLive / wantResumed are the card's row from the live runner and
		// from one rebuilt from the transcript; "" means no row.
		wantLive, wantResumed string
	}{
		{
			name:     "Bob and a notice drained together: the live card names Bob, a resumed one names nobody",
			batches:  [][]func(*testing.T) identity.Subject{{bob, notice}},
			wantLive: "bob@corp.example",
		},
		{
			name:        "a notice and Bob drained together: Bob, live and resumed",
			batches:     [][]func(*testing.T) identity.Subject{{notice, bob}},
			wantLive:    "bob@corp.example",
			wantResumed: "bob@corp.example",
		},
		{
			name:    "Bob answered, then a batch of only notices: nobody, live and resumed",
			batches: [][]func(*testing.T) identity.Subject{{bob}, {notice, notice}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			live := newDrainLoop(t)
			first := drainTextTurn(0, "user", "start")
			first.Author = alice(t)
			live.lastInboundAuthor = first.Author
			require.NoError(t, live.Memory.Append(ctx, first))
			next := 1
			for _, batch := range tc.batches {
				for i, author := range batch {
					in := drainTextTurn(next+i, "inbox", "hello")
					in.Author = author(t)
					require.NoError(t, live.Memory.Append(ctx, in))
				}
				var err error
				_, next, err = live.drainInbox(ctx, next)
				require.NoError(t, err, "drainInbox")
			}
			prior, err := live.Memory.ReadAll(ctx)
			require.NoError(t, err, "ReadAll")

			card := func(author identity.Subject, authorless bool) *channelevents.InteractionField {
				l := loopWithConsolidatedTimeout(t)
				l.Tools = []tool.Tool{&csFakeTool{name: "do_thing"}}
				l.ChannelKind = "slack"
				l.AgentSession = &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Annotations: aliceStarted}}
				l.lastInboundAuthor, l.lastInboundAuthorless = author, authorless
				return requestedByRow(t, l)
			}
			assertRequestedBy(t, card(live.lastInboundAuthor, live.lastInboundAuthorless), tc.wantLive)
			assertRequestedBy(t, card(lastInboundSpeaker(prior)), tc.wantResumed)
		})
	}
}

// A restart-from-here, continuation or takeover child starts from a copy of
// its parent's transcript plus one inbox turn holding the new message, which
// the operator attributes to whoever asked for it (CopyMemoryPrefix). The
// child's runner must then treat THAT person as the speaker: the card names
// them, and so does every other "who is speaking" reader, rather than the
// parent's last human.
//
// A child seeded before the operator stamped an author reads its message as a
// notice nobody sent, and its card names nobody: fail-safe, never the parent's
// speaker.
func TestToolApprovalCard_RestartedChildNamesWhoeverAskedForIt(t *testing.T) {
	carol := func(t *testing.T) identity.Subject { return slackSubject(t, "U_CAROL", "carol@corp.example") }
	bob := func(t *testing.T) identity.Subject { return slackSubject(t, "U_BOB", "bob@corp.example") }

	cases := []struct {
		name string
		// seedAuthor is the Author on the child's seeded inbox turn.
		seedAuthor func(t *testing.T) identity.Subject
		wantValue  string
	}{
		{name: "seed attributed to Bob: the child's card names Bob, not the parent's last speaker", seedAuthor: bob, wantValue: "bob@corp.example"},
		{name: "seed with no author (an older operator): no row, never the parent's last speaker", seedAuthor: func(*testing.T) identity.Subject { return "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			// The parent's history as the child inherits it: Carol started,
			// then Carol spoke again and that turn was consumed.
			parent := newDrainLoop(t)
			first := drainTextTurn(0, "user", "start")
			first.Author = carol(t)
			require.NoError(t, parent.Memory.Append(ctx, first))
			in := drainTextTurn(1, "inbox", "more")
			in.Author = carol(t)
			require.NoError(t, parent.Memory.Append(ctx, in))
			_, next, err := parent.drainInbox(ctx, 1)
			require.NoError(t, err, "drain the parent's turn")

			// The seeded inbox turn, not yet consumed.
			seed := drainTextTurn(next, "inbox", "edited message")
			seed.Author = tc.seedAuthor(t)
			require.NoError(t, parent.Memory.Append(ctx, seed))

			// The child's runner: Run's resume seed, then its resume drain.
			child := &Loop{Memory: parent.Memory}
			prior, err := child.Memory.ReadAll(ctx)
			require.NoError(t, err, "ReadAll")
			child.lastInboundAuthor, child.lastInboundAuthorless = lastInboundSpeaker(prior)
			_, _, err = child.drainInbox(ctx, next)
			require.NoError(t, err, "drain the seeded turn")
			if tc.wantValue != "" {
				assert.Equal(t, tc.seedAuthor(t), child.lastInboundAuthor,
					"the current speaker is whoever asked for the child")
			}

			l := loopWithConsolidatedTimeout(t)
			l.Tools = []tool.Tool{&csFakeTool{name: "do_thing"}}
			l.ChannelKind = "slack"
			l.lastInboundAuthor, l.lastInboundAuthorless = child.lastInboundAuthor, child.lastInboundAuthorless
			assertRequestedBy(t, requestedByRow(t, l), tc.wantValue)
		})
	}
}

// Every card drawn without a requester says why, so llmPathRequester can log
// it: a card that names nobody is otherwise invisible to an operator.
func TestResolveLLMPathRequester_ReportsWhyNoRow(t *testing.T) {
	cases := []struct {
		name        string
		annotations map[string]string
		speaker     identity.Subject
		authorless  bool
		wantReason  string
	}{
		{name: "only notices in the newest batch: a reason", speaker: "user:x", authorless: true, wantReason: "newest inbound batch had no author"},
		{name: "no speaker and no started-by identity: a reason", wantReason: "no speaker and no started-by identity"},
		{name: "speaker not a user: the speaker's reason", speaker: "agentsession:ns/child", wantReason: "not a user subject"},
		{
			name:        "no speaker, started-by identity present: no reason",
			annotations: map[string]string{spiceboxv1alpha1.AnnotationStartedByExternalID: "U_ALICE"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &Loop{ChannelKind: "slack"}
			l.AgentSession = &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations}}
			l.lastInboundAuthor, l.lastInboundAuthorless = tc.speaker, tc.authorless
			id, reason := l.resolveLLMPathRequester()
			assert.Equal(t, tc.wantReason, reason)
			if tc.wantReason != "" {
				assert.False(t, id.HasIdentity(), "no requester means the zero identity")
			}
		})
	}
}
