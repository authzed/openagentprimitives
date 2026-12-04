package pipeline

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
// only thing it may leave behind is the marker, and only on a session the next
// message addressed to the agent will go through — one still being served, or a
// finished one that message would continue — that does not already catch up on
// everything it missed.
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
			name: "finished session: marked for the session that continues the thread, and not continued by the aside",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				return existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseSucceeded)
			},
			ts: asideTS, wantMarker: asideTS, wantSession: true,
		},
		{
			name: "session that crashed: marked, because someone else can still take the thread over with its history",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				s := existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseFailed)
				s.Status.FailureReason = "RunnerCrash"
				return s
			},
			ts: asideTS, wantMarker: asideTS, wantSession: true,
		},
		{
			name: "session ended by a policy halt: ignored, nothing continues it with its history",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				s := existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseFailed)
				s.Status.FailureReason = "ToolGuardHalt"
				return s
			},
			ts: asideTS,
		},
		{
			name: "session archived by the idle sweep: marked without reading its transcript",
			session: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				s := existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseSucceeded)
				s.Status.Conditions = []metav1.Condition{{
					Type: spiceboxv1alpha1.AgentSessionConditionIdle, Status: metav1.ConditionTrue,
					Reason: spiceboxv1alpha1.ReasonAgentSessionArchived, LastTransitionTime: metav1.Now(),
				}}
				return s
			},
			ts: asideTS, wantMarker: asideTS, wantSession: true,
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
			assert.Zero(t, mem.reads, "and no transcript is read to place one")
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

// A cron-spawned thread is found by its output key, filtered on the Channel's
// CURRENT agent class. The listener's copy of the Channel predates an in-place
// class patch, so an aside has to correlate against a fresh read exactly as a
// routed message does, or it resolves no session and is dropped.
func TestDeliver_AsideCorrelatesAgainstTheCurrentChannelSpec(t *testing.T) {
	stored := newChannel("c1")
	sess := existingSession(t, "cron-abc", "", spiceboxv1alpha1.AgentSessionPhaseIdle)
	sess.Labels = map[string]string{spiceboxv1alpha1.LabelOutputChannelKey: sha256HexTest("thread:C1:1")}
	p, _, _, _, cli := newPipeline(t, stored, sess)

	cached := stored.DeepCopy()
	cached.Spec.AgentClass = "class-before-the-patch"
	dec, err := p.Deliver(context.Background(), asideEvent(cached, "1010.000000"))
	require.NoError(t, err)

	assert.Equal(t, channelkinds.OutcomeAside, dec.Outcome)
	assert.Equal(t, "cron-abc", dec.Session.Name)
	assert.Equal(t, "1010.000000", sessionNamed(t, cli, "cron-abc").Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
}

// While an attended child is live a person's next message goes to the child,
// not to the thread's own session. An aside is therefore noted on both: the
// child is shown it ahead of that message, and the watching session — which
// has not seen it either — keeps its own marker for its own next turn.
func TestDeliver_AsideDuringALiveAttendedChildReachesTheChild(t *testing.T) {
	const asideTS = "1010.000000"
	ch := newChannel("c1")
	root := existingSession(t, "builder-root", "", spiceboxv1alpha1.AgentSessionPhaseRunning)
	child := attendedChildWatching(t, "builder-root-child", root.Namespace, root.Name, "req-attended", spiceboxv1alpha1.AgentSessionPhaseRunning)
	p, _, mem, _, cli := newPipeline(t, ch, root, child,
		subagentRequestFor("req-attended", root.Name, spiceboxv1alpha1.SubagentModeAttended))
	p.ReadHistory = func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
			{AuthorDisplayName: "Alice", Text: "<@U_BOB> can you take this one?", TS: asideTS, Aside: true},
		}}, nil
	}
	ctx := context.Background()

	dec, err := p.Deliver(ctx, asideEvent(ch, asideTS))
	require.NoError(t, err)
	require.Equal(t, channelkinds.OutcomeAside, dec.Outcome)
	require.Equal(t, asideTS, sessionNamed(t, cli, root.Name).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
	require.Equal(t, asideTS, sessionNamed(t, cli, child.Name).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS],
		"the session the next message is redirected to is marked too")
	require.Empty(t, mem.appends)

	routed, err := p.Deliver(ctx, routedEvent(ch, "1012.000000"))
	require.NoError(t, err)
	require.Equal(t, channelkinds.OutcomeRouted, routed.Outcome)
	require.Equal(t, child.Name, routed.Session.Name, "the message was redirected to the attended child")

	require.NotEmpty(t, mem.appends)
	first := mem.appends[0]
	assert.Equal(t, child.Name, first.name, "the background lands on the child")
	assert.Contains(t, first.turn.Content[0].Text, "Alice: <@U_BOB> can you take this one?")
	var childTurns []string
	for _, a := range mem.appends {
		if a.name == child.Name {
			childTurns = append(childTurns, a.turn.Content[0].Text)
		}
	}
	require.Len(t, childTurns, 2, "background, then the live message")
	assert.Equal(t, "what did they decide?", childTurns[1])

	assert.NotContains(t, sessionNamed(t, cli, child.Name).Annotations, spiceboxv1alpha1.AnnotationAsidesSinceTS,
		"the child's marker is cleared once it has the asides")
	assert.Equal(t, asideTS, sessionNamed(t, cli, root.Name).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS],
		"the watching session was not shown them and keeps its marker")
}

// pagedHistory serves a thread one fixed page at a time, keyed by the cursor
// the caller passes back, and records the cursors it was asked for.
type pagedHistory struct {
	pages   map[string]channelkinds.HistoryPage // by ReadHistoryOpts.Cursor; "" is the first page
	errs    map[string]error
	cursors []string
}

func (h *pagedHistory) read(_ context.Context, _ *spiceboxv1alpha1.Channel, _ string, opts channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
	h.cursors = append(h.cursors, opts.Cursor)
	if err := h.errs[opts.Cursor]; err != nil {
		return channelkinds.HistoryPage{}, err
	}
	return h.pages[opts.Cursor], nil
}

func aside(author, text, ts string) channelkinds.HistoryMessage {
	return channelkinds.HistoryMessage{AuthorDisplayName: author, Text: text, TS: ts, Aside: true}
}

// A thread longer than one page of history is read to the end. The asides on
// the later pages were withheld from the agent exactly as the first page's
// were, and the marker is the only record that they exist.
func TestDeliver_AsideCatchUpReadsEveryPage(t *testing.T) {
	const since = "1009.000000"
	ch := newChannel("c1")
	p, _, mem, _, cli := newPipeline(t, ch, asidesSession(t, since))
	hist := &pagedHistory{pages: map[string]channelkinds.HistoryPage{
		"": {
			Messages:   []channelkinds.HistoryMessage{aside("Alice", "<@U_BOB> first page", since)},
			HasMore:    true,
			NextCursor: "page-2",
		},
		"page-2": {
			Messages:   []channelkinds.HistoryMessage{aside("Bob", "<@U_ALICE> second page", "1010.000000")},
			HasMore:    true,
			NextCursor: "page-3",
		},
		"page-3": {
			Messages: []channelkinds.HistoryMessage{aside("Cara", "<@U_BOB> third page", "1011.000000")},
		},
	}}
	p.ReadHistory = hist.read

	_, err := p.Deliver(context.Background(), routedEvent(ch, "1012.000000"))
	require.NoError(t, err)

	assert.Equal(t, []string{"", "page-2", "page-3"}, hist.cursors, "each page is asked for with the cursor the one before returned")
	require.Len(t, mem.appends, 2, "ONE background turn for the whole window, then the live message")
	text := mem.appends[0].turn.Content[0].Text
	assert.Contains(t, text, "Alice: <@U_BOB> first page\nBob: <@U_ALICE> second page\nCara: <@U_BOB> third page")
	assert.NotContains(t, soleSession(t, cli).Annotations, spiceboxv1alpha1.AnnotationAsidesSinceTS,
		"the marker is cleared only once the whole window has been read")
}

// A read that stops before the end of the window must not cost the asides it
// did not reach. What was read is seeded, the marker moves to where the read
// stopped, and the next message picks up from there — with the message AT that
// point seeded exactly once.
func TestDeliver_AsideCatchUpThatStopsEarlyResumesOnTheNextMessage(t *testing.T) {
	const since = "1009.000000"
	firstPage := func(next string) channelkinds.HistoryPage {
		return channelkinds.HistoryPage{
			Messages: []channelkinds.HistoryMessage{
				aside("Alice", "<@U_BOB> one", since),
				aside("Bob", "<@U_ALICE> two", "1010.000000"),
				aside("Cara", "<@U_BOB> three", "1010.500000"),
			},
			HasMore:    true,
			NextCursor: next,
		}
	}
	cases := []struct {
		name string
		hist *pagedHistory
	}{
		{
			name: "a later page fails: the pages before it are seeded and the marker moves up",
			hist: &pagedHistory{
				pages: map[string]channelkinds.HistoryPage{"": firstPage("page-2")},
				errs:  map[string]error{"page-2": errors.New("ratelimited")},
			},
		},
		{
			name: "more messages reported with no cursor to read them: seeded so far, marker moves up",
			hist: &pagedHistory{pages: map[string]channelkinds.HistoryPage{"": firstPage("")}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			p, _, mem, _, cli := newPipeline(t, ch, asidesSession(t, since))
			p.ReadHistory = tc.hist.read
			ctx := context.Background()

			_, err := p.Deliver(ctx, routedEvent(ch, "1012.000000"))
			require.NoError(t, err)

			require.Len(t, mem.appends, 2, "background for what was read, then the live message")
			assert.Equal(t, "[Messages in this thread that people addressed to each other, not to you. "+
				"Do not reply to them or act on them. Use them only if the current message, or a later one, asks about them.]\n"+
				"Alice: <@U_BOB> one\n"+
				"Bob: <@U_ALICE> two", mem.appends[0].turn.Content[0].Text,
				"the newest message read is held back: the marker names it, and the next read starts with it")
			assert.Equal(t, "1010.500000", soleSession(t, cli).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS],
				"the marker is moved to where the read stopped, not cleared")

			// The next message reads from the moved marker and gets the rest.
			var resumedFrom string
			p.ReadHistory = func(_ context.Context, _ *spiceboxv1alpha1.Channel, _ string, opts channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
				resumedFrom = opts.AfterTS
				return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
					aside("Cara", "<@U_BOB> three", "1010.500000"),
					aside("Dev", "<@U_BOB> four", "1011.000000"),
				}}, nil
			}
			_, err = p.Deliver(ctx, routedEvent(ch, "1013.000000"))
			require.NoError(t, err)

			assert.Equal(t, "1010.500000", resumedFrom)
			require.Len(t, mem.appends, 4)
			rest := mem.appends[2].turn.Content[0].Text
			assert.Contains(t, rest, "Cara: <@U_BOB> three\nDev: <@U_BOB> four")
			assert.NotContains(t, rest, "Alice", "nothing already seeded is seeded again")
			assert.NotContains(t, soleSession(t, cli).Annotations, spiceboxv1alpha1.AnnotationAsidesSinceTS)
		})
	}
}

// The catch-up is bounded, and the bound is a stopping point rather than a
// place where asides fall off: it stops asking after maxAsidePages and resumes
// from there.
func TestDeliver_AsideCatchUpStopsAtThePageLimit(t *testing.T) {
	const since = "1009.000000"
	ch := newChannel("c1")
	p, _, mem, _, cli := newPipeline(t, ch, asidesSession(t, since))
	reads := 0
	p.ReadHistory = func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		reads++
		// An endless thread: every page has one more aside and says there is more.
		return channelkinds.HistoryPage{
			Messages:   []channelkinds.HistoryMessage{aside("Alice", "<@U_BOB> again", fmt.Sprintf("1009.%06d", reads))},
			HasMore:    true,
			NextCursor: "next",
		}, nil
	}

	_, err := p.Deliver(context.Background(), routedEvent(ch, "1012.000000"))
	require.NoError(t, err)

	assert.Equal(t, maxAsidePages, reads)
	require.Len(t, mem.appends, 2)
	assert.Equal(t, fmt.Sprintf("1009.%06d", maxAsidePages), soleSession(t, cli).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS],
		"the marker names the last message read, which the next message starts from")
}

// Two reads that say nothing about asides must not be taken for "there are
// none": the marker is the only record of them, and clearing it loses them.
func TestDeliver_AsideCatchUpKeepsTheMarkerWhenTheReadCannotAnswer(t *testing.T) {
	const since = "1009.000000"
	cases := []struct {
		name string
		page channelkinds.HistoryPage
	}{
		{
			name: "the channel could not tell asides apart: nothing seeded, marker kept",
			page: channelkinds.HistoryPage{
				Messages:      []channelkinds.HistoryMessage{{AuthorDisplayName: "Alice", Text: "<@U_BOB> can you take this one?", TS: since}},
				AsidesUnknown: true,
			},
		},
		{
			name: "only the marker's own message was read before the read stopped: nothing seeded, marker kept",
			page: channelkinds.HistoryPage{
				Messages: []channelkinds.HistoryMessage{aside("Alice", "<@U_BOB> can you take this one?", since)},
				HasMore:  true,
			},
		},
		{
			name: "the read stopped early and its messages were not oldest-first: no resume point, marker kept",
			page: channelkinds.HistoryPage{
				Messages: []channelkinds.HistoryMessage{
					aside("Bob", "<@U_ALICE> newer", "1011.000000"),
					aside("Alice", "<@U_BOB> older", "1010.000000"),
				},
				HasMore: true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			p, _, mem, _, cli := newPipeline(t, ch, asidesSession(t, since))
			p.ReadHistory = func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
				return tc.page, nil
			}

			dec, err := p.Deliver(context.Background(), routedEvent(ch, "1012.000000"))
			require.NoError(t, err)
			require.Equal(t, channelkinds.OutcomeRouted, dec.Outcome)

			require.Len(t, mem.appends, 1, "only the live message lands")
			assert.Equal(t, since, soleSession(t, cli).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
		})
	}
}

// newPipelineObservingStatusWrites is newPipeline with a hook that fires just
// before every AgentSession status write — which is how a fork trigger is
// written — so a test can see what had already happened by then.
func newPipelineObservingStatusWrites(t *testing.T, beforeStatusWrite func(), objs ...client.Object) (*Pipeline, *fakeMemory, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(withHealthyAgentClass(t, objs)...).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				beforeStatusWrite()
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				beforeStatusWrite()
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).
		Build()
	p, _, mem, _ := newPipelineOn(t, cli)
	return p, mem, cli
}

// Replies people trade after a session has ended still reach the session that
// continues the thread, and reach it BEFORE the message that continued it. The
// forking message never passes through the delivery path, so the background is
// appended to the finished session ahead of the fork trigger and travels to the
// child with the copied transcript.
func TestDeliver_AsidesAfterASessionEndsAreSeededAheadOfTheFork(t *testing.T) {
	const asideTS = "1010.000000"
	cases := []struct {
		name     string
		parent   func(t *testing.T) *spiceboxv1alpha1.AgentSession
		wantMode string
	}{
		{
			name: "the same person continues a finished session",
			parent: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				return existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseSucceeded)
			},
			wantMode: spiceboxv1alpha1.PendingRestartModeInherit,
		},
		{
			name: "someone else takes a finished session over, with its history",
			parent: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				return existingSession(t, "c1-abc", "U_SOMEONE_ELSE", spiceboxv1alpha1.AgentSessionPhaseSucceeded)
			},
			wantMode: spiceboxv1alpha1.PendingRestartModeTakeover,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			parent := tc.parent(t)
			var mem *fakeMemory
			appendsAtTrigger := -1
			p, mem, cli := newPipelineObservingStatusWrites(t, func() { appendsAtTrigger = len(mem.appends) }, ch, parent)
			reads := 0
			p.ReadHistory = func(_ context.Context, _ *spiceboxv1alpha1.Channel, _ string, opts channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
				reads++
				assert.Equal(t, asideTS, opts.AfterTS)
				return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
					aside("Alice", "<@U_BOB> can you take this one?", asideTS),
					aside("Bob", "<@U_ALICE> yes, on it", "1011.000000"),
				}}, nil
			}
			ctx := context.Background()

			dec, err := p.Deliver(ctx, asideEvent(ch, asideTS))
			require.NoError(t, err)
			require.Equal(t, channelkinds.OutcomeAside, dec.Outcome)
			require.Equal(t, asideTS, sessionNamed(t, cli, parent.Name).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS],
				"an aside after the session ended is noted on it")
			require.Nil(t, pendingRestartOf(t, cli, parent.Name), "and forks nothing")

			dec, err = p.Deliver(ctx, routedEvent(ch, "1012.000000"))
			require.NoError(t, err)
			require.Equal(t, channelkinds.OutcomeForkPending, dec.Outcome)

			pr := pendingRestartOf(t, cli, parent.Name)
			require.NotNil(t, pr)
			assert.Equal(t, tc.wantMode, pr.Mode)
			assert.Equal(t, "what did they decide?", pr.NewUserText, "the trigger carries the message alone, as before")

			require.Len(t, mem.appends, 1, "the background is the only turn channelsd appends; the operator appends the message")
			assert.Equal(t, parent.Name, mem.appends[0].name, "appended to the finished session, whose transcript the child inherits")
			assert.Contains(t, mem.appends[0].turn.Content[0].Text, "Alice: <@U_BOB> can you take this one?\nBob: <@U_ALICE> yes, on it")
			assert.Equal(t, 1, appendsAtTrigger, "the background was in the transcript before the trigger let the operator copy it")
			assert.Equal(t, 1, reads)
			assert.NotContains(t, sessionNamed(t, cli, parent.Name).Annotations, spiceboxv1alpha1.AnnotationAsidesSinceTS,
				"seeded, so there is no cursor left for the child to carry and seed a second time")
		})
	}
}

// The forks that must NOT be seeded this way.
func TestDeliver_AsidesAreNotSeededAheadOfAFork(t *testing.T) {
	const since = "1010.000000"
	cases := []struct {
		name        string
		parent      func(t *testing.T) *spiceboxv1alpha1.AgentSession
		wantInherit bool
	}{
		{
			// A fresh child is handed nothing from before the halt, and that
			// includes what people said to each other in the thread.
			name: "takeover after a policy halt: the child starts fresh, so nothing is read or appended",
			parent: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				s := existingSession(t, "c1-abc", "U_SOMEONE_ELSE", spiceboxv1alpha1.AgentSessionPhaseFailed)
				s.Status.FailureReason = "ToolGuardHalt"
				return s
			},
		},
		{
			// That fork may already have copied the transcript; a turn appended
			// behind the copy would reach nobody and clear the marker that can.
			name: "a fork is already pending: the marker is left for the child to carry",
			parent: func(t *testing.T) *spiceboxv1alpha1.AgentSession {
				s := existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseSucceeded)
				s.Status.PendingRestart = &spiceboxv1alpha1.PendingRestart{
					Mode: spiceboxv1alpha1.PendingRestartModeInherit, NewUserText: "an earlier message", TargetSessionName: "c1-abc-next",
				}
				return s
			},
			wantInherit: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChannel("c1")
			parent := tc.parent(t)
			parent.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS] = since
			p, _, mem, _, cli := newPipeline(t, ch, parent)
			p.ReadHistory = func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
				t.Error("history must not be read for this fork")
				return channelkinds.HistoryPage{}, nil
			}

			dec, err := p.Deliver(context.Background(), routedEvent(ch, "1012.000000"))
			require.NoError(t, err)
			require.Equal(t, channelkinds.OutcomeForkPending, dec.Outcome)

			assert.Empty(t, mem.appends)
			got := sessionNamed(t, cli, parent.Name)
			assert.Equal(t, since, got.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
			require.NotNil(t, got.Status.PendingRestart)
			if !tc.wantInherit {
				assert.False(t, got.Status.PendingRestart.InheritHistory)
			}
		})
	}
}

// A session the idle sweep archived is forked only when its transcript is gone,
// and it stays wakeable until the operator has replaced it. Seeding the
// background into it would give it a transcript of exactly one turn, so the
// next message to arrive before the fork completes would find it resumable,
// land in it, and wake it — leaving the fork it should have joined behind. The
// marker stays on the parent for the child to carry instead.
func TestDeliver_AsideSeedingDoesNotMakeASweptParentResumable(t *testing.T) {
	const since = "1010.000000"
	ch := newChannel("c1")
	parent := existingSession(t, "c1-abc", "U_S", spiceboxv1alpha1.AgentSessionPhaseSucceeded)
	parent.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.AgentSessionConditionIdle, Status: metav1.ConditionFalse,
		Reason: spiceboxv1alpha1.ReasonAgentSessionArchived, LastTransitionTime: metav1.Now(),
	}}
	parent.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS] = since
	p, _, mem, nats, cli := newPipeline(t, ch, parent) // mem.seeded left empty: the transcript was reclaimed
	reads := 0
	p.ReadHistory = func(context.Context, *spiceboxv1alpha1.Channel, string, channelkinds.ReadHistoryOpts) (channelkinds.HistoryPage, error) {
		reads++
		return channelkinds.HistoryPage{Messages: []channelkinds.HistoryMessage{
			aside("Alice", "<@U_BOB> can you take this one?", since),
		}}, nil
	}
	ctx := context.Background()

	first := routedEvent(ch, "1012.000000")
	dec, err := p.Deliver(ctx, first)
	require.NoError(t, err)
	require.Equal(t, channelkinds.OutcomeForkPending, dec.Outcome, "no transcript to resume into, so the first message forks")
	pr := pendingRestartOf(t, cli, parent.Name)
	require.NotNil(t, pr)
	require.Equal(t, first.MessageText, pr.NewUserText)
	assert.Empty(t, mem.appends, "nothing is appended to a parent whose only turn it would be")
	assert.Zero(t, reads, "the catch-up is left to the session that continues the thread")
	assert.Equal(t, since, sessionNamed(t, cli, parent.Name).Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS],
		"the marker stays for the child to carry")

	second := routedEvent(ch, "1013.000000")
	second.MessageText = "and who is doing it?"
	dec, err = p.Deliver(ctx, second)
	require.NoError(t, err)
	assert.Equal(t, channelkinds.OutcomeForkPending, dec.Outcome, "the second message still meets the pending fork")
	assert.Empty(t, dec.Session.Name, "and is not routed into the parent")

	assert.Empty(t, mem.appends, "nothing is appended to the parent for the second message either")
	assert.Empty(t, nats.subjects, "no wakeup is published to it")
	got := sessionNamed(t, cli, parent.Name)
	assert.NotContains(t, got.Annotations, spiceboxv1alpha1.AnnotationWakeRequestedAt, "and its reaped runner is not asked back")
	require.NotNil(t, got.Status.PendingRestart)
	assert.Equal(t, first.MessageText, got.Status.PendingRestart.NewUserText, "the first message's fork is the one still pending")
	assert.Equal(t, since, got.Annotations[spiceboxv1alpha1.AnnotationAsidesSinceTS])
}
