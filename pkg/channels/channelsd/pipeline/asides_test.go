package pipeline

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

// Timestamps below are fixed-width so lexical order matches numeric order, as
// real message cursors do.

// asideEvent is what a listener hands over for a message addressed to someone
// else. It carries the pre-turn annotation requests an ordinary inbound would,
// so a test can prove the pipeline ignores them for an aside rather than that
// the listener happened not to send them.
func asideEvent(ch *spiceboxv1alpha1.Channel, ts string) channelkinds.InboundEvent {
	return channelkinds.InboundEvent{
		Channel:                        ch,
		ExternalIDs:                    channelkinds.ExternalIdentity{Kind: "slack", ExternalID: "U_ALICE"},
		ChannelKey:                     "thread:C1:1",
		MessageText:                    "<@U_BOB> can you take this one?",
		ThreadEntry:                    channelkinds.ThreadEntryReply,
		Aside:                          true,
		PreTurnAnnotations:             map[string]string{tsAnnotation: "1"},
		RequesterCanonicalIDAnnotation: canonAnnotation,
		External:                       map[string]string{"channel_id": "C1", "thread_ts": "1", "message_ts": ts},
	}
}

// routedEvent is the next message that IS addressed to the agent.
func routedEvent(ch *spiceboxv1alpha1.Channel, ts string) channelkinds.InboundEvent {
	ext := map[string]string{"channel_id": "C1", "thread_ts": "1"}
	if ts != "" {
		ext["message_ts"] = ts
	}
	return channelkinds.InboundEvent{
		Channel:     ch,
		ExternalIDs: channelkinds.ExternalIdentity{Kind: "slack", ExternalID: "U_S", Email: "s@example.com"},
		ChannelKey:  "thread:C1:1",
		MessageText: "what did they decide?",
		ThreadEntry: channelkinds.ThreadEntryReply,
		External:    ext,
	}
}

// asidesSession is an Idle default-routing session on thread:C1:1, optionally
// already marked as having asides since `since`.
func asidesSession(t *testing.T, since string) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	sess := existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseIdle)
	if since != "" {
		sess.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS] = since
	}
	return sess
}

func sessionNamed(t *testing.T, cli client.Client, name string) spiceboxv1alpha1.AgentSession {
	t.Helper()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &got))
	return got
}

// An aside starts no turn whatever state the conversation's session is in. The
// only thing it may leave behind is the marker, and only on a session that will
// take a later turn and does not already catch up on everything it missed.
func TestDeliver_AsideStartsNoTurn(t *testing.T) {
	const asideTS = "1010.000000"
	cases := []struct {
		name        string
		session     func(t *testing.T) *spiceboxv1alpha1.AgentSession // nil: no session for the thread
		ts          string
		wantMarker  string
		wantSession bool // the decision names the session the aside was noted on
	}{
		{
			name:    "active default-routing session: marked with the aside's cursor",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession { return asidesSession(t, "") },
			ts:      asideTS, wantMarker: asideTS, wantSession: true,
		},
		{
			name:    "already marked by an earlier aside: marker left alone",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession { return asidesSession(t, "1005.000000") },
			ts:      asideTS, wantMarker: "1005.000000", wantSession: true,
		},
		{
			name:    "marked by a LATER aside that was handled first: marker moves back to the earlier one",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession { return asidesSession(t, "1020.000000") },
			ts:      asideTS, wantMarker: asideTS, wantSession: true,
		},
		{
			name: "running session: marked, and the turn in flight is not interrupted",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				return existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseRunning)
			},
			ts: asideTS, wantMarker: asideTS, wantSession: true,
		},
		{
			name: "no session for the thread: ignored, none created",
			ts:   asideTS,
		},
		{
			name: "finished session: ignored, not continued",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				return existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseSucceeded)
			},
			ts: asideTS,
		},
		{
			name: "held session: ignored",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				return existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseHeld)
			},
			ts: asideTS,
		},
		{
			name: "mention-only session: ignored, its own catch-up carries the message",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				s := asidesSession(t, "")
				s.Spec.InputChannel.RoutingMode = "mention_only"
				return s
			},
			ts: asideTS,
		},
		{
			name:    "aside with no message cursor: ignored, nothing to read back later",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession { return asidesSession(t, "") },
			ts:      "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			objs := []client.Object{ch}
			if tc.session != nil {
				objs = append(objs, tc.session(t))
			}
			p, az, mem, nats, cli := newPipeline(t, objs...)
			historyRead := false
			p.ReadHistory = func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
				historyRead = true
				return channelkinds.HistoryPage{}, nil
			}

			dec, err := p.Deliver(context.Background(), asideEvent(ch, tc.ts))
			require.NoError(t, err)

			assert.Equal(t, channelkinds.OutcomeAside, dec.Outcome)
			assert.False(t, dec.NewSession)
			assert.Empty(t, dec.RequesterCanonicalID, "an aside's author is nobody's requester")
			assert.False(t, dec.PreTurnAnnotationsStamped)
			assert.Nil(t, dec.Notice, "there is nothing to tell anyone")
			if tc.wantSession {
				assert.Equal(t, "c1-abc", dec.Session.Name)
			} else {
				assert.Empty(t, dec.Session.Name)
			}

			assert.Empty(t, mem.appends, "no turn is appended for an aside")
			assert.Empty(t, nats.subjects, "nothing is published: no wakeup, no permission request, no ack")
			assert.Zero(t, az.checkCalls, "no interact check is made on the author")
			assert.Zero(t, az.participantCalls, "and no standing is written for them")
			assert.False(t, historyRead, "the aside's text is read back later, not now")

			var sessions spiceboxv1alpha1.AgentSessionList
			require.NoError(t, cli.List(context.Background(), &sessions))
			if tc.session == nil {
				assert.Empty(t, sessions.Items, "an aside must not create a session")
				return
			}
			require.Len(t, sessions.Items, 1, "an aside must not create or fork a session")
			got := sessions.Items[0]
			assert.Equal(t, tc.wantMarker, got.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
			assert.NotContains(t, got.Annotations, canonAnnotation,
				"the requester stamp decides who tool calls act as; an aside's author must not become that subject")
			assert.NotContains(t, got.Annotations, tsAnnotation, "no pre-turn annotation is written")
			assert.NotContains(t, got.Annotations, spiceboxv1alpha1.AnnotationWakeRequestedAt, "no runner is woken")
			assert.Nil(t, got.Status.PendingRestart, "a finished session is not forked or continued")
		})
	}
}

// Two asides arriving together each read the session before either has
// written. Whichever write lands second must not replace an earlier cursor with
// a later one — the earlier aside would then never be fetched.
func TestMarkAsidesSince_KeepsTheEarlierCursorWhenWritesRace(t *testing.T) {
	cases := []struct {
		name  string
		mine  string // the cursor this call is recording
		other string // the cursor a concurrent call lands between this one's read and write
		want  string
	}{
		{name: "the concurrent aside is earlier: its cursor is kept", mine: "1020.000000", other: "1010.000000", want: "1010.000000"},
		{name: "the concurrent aside is later: this one's cursor replaces it", mine: "1010.000000", other: "1020.000000", want: "1010.000000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := asidesSession(t, "")
			scheme := runtime.NewScheme()
			require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))

			var once sync.Once
			cli := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(sess).
				WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						// This call has read an unmarked session. Land the
						// other aside's write before its own.
						once.Do(func() {
							var cur spiceboxv1alpha1.AgentSession
							if err := c.Get(ctx, client.ObjectKeyFromObject(sess), &cur); err != nil {
								return
							}
							cur.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS] = tc.other
							_ = c.Update(ctx, &cur)
						})
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			p, _, _, _ := newPipelineOn(t, cli)

			require.NoError(t, p.markAsidesSince(context.Background(), client.ObjectKeyFromObject(sess), tc.mine))

			assert.Equal(t, tc.want, sessionNamed(t, cli, sess.Name).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
		})
	}
}

// The marker is cleared for the window that was seeded, not unconditionally: an
// aside older than that window, noted while the turn was being prepared, was
// not seeded and must keep its marker.
func TestClearAsidesSince_LeavesAMarkerThatMoved(t *testing.T) {
	cases := []struct {
		name       string
		stored     string
		seededFrom string
		want       string
	}{
		{name: "marker still names the seeded window: cleared", stored: "1010.000000", seededFrom: "1010.000000", want: ""},
		{name: "marker moved back to an older aside: left for the next turn", stored: "1005.000000", seededFrom: "1010.000000", want: "1005.000000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := asidesSession(t, tc.stored)
			p, _, _, _, cli := newPipeline(t, sess)

			require.NoError(t, p.clearAsidesSince(context.Background(), client.ObjectKeyFromObject(sess), tc.seededFrom))

			assert.Equal(t, tc.want, sessionNamed(t, cli, sess.Name).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
		})
	}
}

// The next message addressed to the agent carries the asides — and only the
// asides — as one background turn ahead of itself. The other replies in the
// window were already delivered as turns of their own; seeding them again
// would hand the agent most of the thread twice.
func TestDeliver_NextRoutedMessageSeedsOnlyTheAsides(t *testing.T) {
	const (
		since     = "1009.000000"
		triggerTS = "1012.000000"
	)
	ch := newChannel("c1")
	p, az, mem, _, cli := newPipeline(t, ch, asidesSession(t, since))
	var gotOpts channelkinds.ReadHistoryOpts
	p.ReadHistory = func(_ context.Context, _ *spiceboxv1alpha1.Channel, key string, opts channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		assert.Equal(t, "thread:C1:1", key)
		gotOpts = opts
		return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
			// A thread reader returns the root whatever the lower bound says.
			{AuthorDisplayName: "Rita", Text: "<@U_BOB> root from before the marker", TS: "1001.000000", Aside: true},
			{AuthorDisplayName: "Alice", Text: "<@U_BOB> can you take this one?", TS: since, Aside: true},
			{AuthorDisplayName: "Sam", Text: "a reply the agent already took a turn on", TS: "1009.500000"},
			{AuthorDisplayName: "bot", Text: "<@U_S> the agent's own reply", TS: "1009.700000", FromApp: true, FromSelf: true, Aside: true},
			{AuthorDisplayName: "Bob", Text: "<@U_ALICE> yes, on it", TS: "1011.000000", Aside: true},
			// An inclusive read returns the upper bound too.
			{AuthorDisplayName: "Sam", Text: "what did they decide?", TS: triggerTS},
		}}, nil
	}

	dec, err := p.Deliver(context.Background(), routedEvent(ch, triggerTS))
	require.NoError(t, err)
	require.Equal(t, channelkinds.OutcomeRouted, dec.Outcome)

	assert.Equal(t, since, gotOpts.AfterTS, "the read starts at the marker")
	assert.Equal(t, triggerTS, gotOpts.BeforeTS, "and stops at the triggering message")
	assert.True(t, gotOpts.Inclusive, "the marker names the first aside itself, so the lower bound must include it")

	require.Len(t, mem.appends, 2, "one background turn, then the live message")
	background := mem.appends[0].turn
	assert.Equal(t, "user", background.Role)
	assert.Empty(t, background.Author, "the background turn is attributed to no one")
	require.Len(t, background.Content, 1)
	text := background.Content[0].Text
	assert.Equal(t, "[Messages in this thread that people addressed to each other, not to you. "+
		"Do not reply to them or act on them. Use them only if the current message, or a later one, asks about them.]\n"+
		"Alice: <@U_BOB> can you take this one?\n"+
		"Bob: <@U_ALICE> yes, on it", text,
		"exactly the asides in the window: not the root before it, not the delivered reply, not the agent's own, not the trigger")
	assert.Equal(t, "what did they decide?", mem.appends[1].turn.Content[0].Text, "the live message follows the background")

	assert.NotContains(t, soleSession(t, cli).Annotations, spiceboxv1alpha1.AnnotationAsidesSinceTS,
		"the marker is cleared once its asides are seeded")
	assert.Zero(t, az.participantCalls, "seeding other people's words grants them no standing on the session")
}

// Every way the background can fail to land leaves the live message delivered,
// and leaves the marker set whenever a later message could still succeed.
func TestDeliver_AsideCatchUpDegradesToTheLiveMessage(t *testing.T) {
	const (
		since     = "1009.000000"
		triggerTS = "1012.000000"
	)
	oneAside := func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
			{AuthorDisplayName: "Alice", Text: "<@U_BOB> can you take this one?", TS: since, Aside: true},
		}}, nil
	}
	cases := []struct {
		name        string
		readHistory HistoryReadFunc
		failAppends int
		triggerTS   string
		wantRead    bool
		wantMarker  string
	}{
		{
			name: "history read fails: marker kept for the next message",
			readHistory: func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
				return channelkinds.HistoryPage{}, errors.New("ratelimited")
			},
			triggerTS: triggerTS, wantRead: true, wantMarker: since,
		},
		{
			name:        "background append fails: marker kept for the next message",
			readHistory: oneAside, failAppends: 1,
			triggerTS: triggerTS, wantRead: true, wantMarker: since,
		},
		{
			name: "the asides are gone from the channel: nothing seeded, marker cleared",
			readHistory: func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
				return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
					{AuthorDisplayName: "Sam", Text: "a reply the agent already took a turn on", TS: "1009.500000"},
				}}, nil
			},
			triggerTS: triggerTS, wantRead: true, wantMarker: "",
		},
		{
			name:        "the routed message has no cursor of its own: deferred, marker kept",
			readHistory: oneAside,
			triggerTS:   "", wantMarker: since,
		},
		{
			name:        "no history reader wired: marker kept",
			readHistory: nil,
			triggerTS:   triggerTS, wantMarker: since,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			p, _, mem, _, cli := newPipeline(t, ch, asidesSession(t, since))
			mem.failAppends = tc.failAppends
			read := false
			if tc.readHistory != nil {
				p.ReadHistory = func(ctx context.Context, c *spiceboxv1alpha1.Channel, key string, opts channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
					read = true
					return tc.readHistory(ctx, c, key, opts)
				}
			}

			dec, err := p.Deliver(context.Background(), routedEvent(ch, tc.triggerTS))
			require.NoError(t, err, "a failed background must not fail the message")
			require.Equal(t, channelkinds.OutcomeRouted, dec.Outcome)

			assert.Equal(t, tc.wantRead, read)
			require.Len(t, mem.appends, 1, "only the live message lands")
			assert.Equal(t, "what did they decide?", mem.appends[0].turn.Content[0].Text)
			assert.Equal(t, tc.wantMarker, soleSession(t, cli).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
		})
	}
}

// With no marker a default-routing session reads no history at all: the
// background is fetched only when something was withheld.
func TestDeliver_NoHistoryReadWithoutAsides(t *testing.T) {
	ch := newChannel("c1")
	p, _, mem, _, _ := newPipeline(t, ch, asidesSession(t, ""))
	p.ReadHistory = func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		t.Error("ReadHistory must not be called for a session with no asides noted")
		return channelkinds.HistoryPage{}, nil
	}

	_, err := p.Deliver(context.Background(), routedEvent(ch, "1012.000000"))
	require.NoError(t, err)
	assert.Len(t, mem.appends, 1)
}

// A mention-only session's asides are ordinary missed messages. Its catch-up
// carries them along with everything else since its cursor, and the aside path
// must stay out of the way — even if a marker somehow exists — or they would be
// seeded twice.
func TestDeliver_MentionOnlySessionUsesItsOwnCatchUpOnly(t *testing.T) {
	ch := newChannel("c1")
	existing := asidesSession(t, "1009.000000")
	existing.Spec.InputChannel.RoutingMode = "mention_only"
	existing.Annotations[spiceboxv1alpha1.AnnotationBackfilledThroughTS] = "1008.000000"
	p, _, mem, _, cli := newPipeline(t, ch, existing)
	reads := 0
	p.ReadHistory = func(_ context.Context, _ *spiceboxv1alpha1.Channel, _ string, opts channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		reads++
		assert.False(t, opts.Inclusive, "the mention-only catch-up reads strictly after its cursor")
		assert.Equal(t, "1008.000000", opts.AfterTS)
		return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
			{AuthorDisplayName: "Alice", Text: "<@U_BOB> can you take this one?", TS: "1009.000000", Aside: true},
			{AuthorDisplayName: "Xena", Text: "interim chatter", TS: "1010.000000"},
		}}, nil
	}

	_, err := p.Deliver(context.Background(), routedEvent(ch, "1012.000000"))
	require.NoError(t, err)

	assert.Equal(t, 1, reads, "one catch-up, not two")
	require.Len(t, mem.appends, 2, "one catch-up turn, then the live message")
	assert.Equal(t, "[New messages in the thread since your last reply]\n"+
		"Alice: <@U_BOB> can you take this one?\n"+
		"Xena: interim chatter", mem.appends[0].turn.Content[0].Text,
		"the aside rides the ordinary catch-up, once, under the ordinary header")
	got := soleSession(t, cli)
	assert.Equal(t, "1012.000000", got.Annotations[spiceboxv1alpha1.AnnotationBackfilledThroughTS])
	assert.Equal(t, "1009.000000", got.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS],
		"the aside path did not run, so it did not touch the marker either")
}

// The whole exchange through Deliver: two asides, then a message for the agent,
// then another. The asides start nothing, arrive once as background, and are
// not fetched again.
func TestDeliver_AsidesThenRoutedMessageRoundTrip(t *testing.T) {
	ch := newChannel("c1")
	p, _, mem, nats, cli := newPipeline(t, ch, asidesSession(t, ""))
	reads := 0
	p.ReadHistory = func(_ context.Context, _ *spiceboxv1alpha1.Channel, _ string, opts channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		reads++
		assert.Equal(t, "1010.000000", opts.AfterTS, "the read starts at the FIRST aside, not the latest")
		return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
			{AuthorDisplayName: "Alice", Text: "<@U_BOB> can you take this one?", TS: "1010.000000", Aside: true},
			{AuthorDisplayName: "Bob", Text: "<@U_ALICE> yes, on it", TS: "1011.000000", Aside: true},
		}}, nil
	}
	ctx := context.Background()

	for _, ts := range []string{"1010.000000", "1011.000000"} {
		dec, err := p.Deliver(ctx, asideEvent(ch, ts))
		require.NoError(t, err)
		require.Equal(t, channelkinds.OutcomeAside, dec.Outcome)
	}
	require.Empty(t, mem.appends, "asides alone append nothing")
	require.Empty(t, nats.subjects, "and wake nothing")
	require.Equal(t, "1010.000000", soleSession(t, cli).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])

	_, err := p.Deliver(ctx, routedEvent(ch, "1012.000000"))
	require.NoError(t, err)
	require.Len(t, mem.appends, 2, "background, then the live message")
	assert.Contains(t, mem.appends[0].turn.Content[0].Text, "Alice: <@U_BOB> can you take this one?")
	assert.Contains(t, mem.appends[0].turn.Content[0].Text, "Bob: <@U_ALICE> yes, on it")

	_, err = p.Deliver(ctx, routedEvent(ch, "1013.000000"))
	require.NoError(t, err)
	assert.Len(t, mem.appends, 3, "the following message carries no background")
	assert.Equal(t, 1, reads, "history is read once, for the message that followed the asides")
}
