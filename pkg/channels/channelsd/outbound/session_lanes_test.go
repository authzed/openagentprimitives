package outbound

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
)

func laneMsg(key string, i int) *nats.Msg {
	return &nats.Msg{Subject: key, Data: []byte(fmt.Sprint(i))}
}

// The failure this exists to prevent: one session's slow delivery held every
// other session's output behind it, for twenty minutes on a live cluster.
func TestSessionLanes_BlockedSessionDoesNotHoldUpOthers(t *testing.T) {
	release := make(chan struct{})
	delivered := make(chan string, 1)
	lanes := newSessionLanes(context.Background(), 4, 0, func(m *nats.Msg) {
		if m.Subject == "slow" {
			<-release
			return
		}
		delivered <- m.Subject
	})

	lanes.dispatch("slow", laneMsg("slow", 0))
	lanes.dispatch("fast", laneMsg("fast", 0))

	select {
	case got := <-delivered:
		assert.Equal(t, "fast", got)
	case <-time.After(5 * time.Second):
		t.Fatal("a session's envelope waited on another session's stuck delivery")
	}
	close(release)
	lanes.wait()
}

func TestSessionLanes_PreservesOrderWithinASession(t *testing.T) {
	const sessions, perSession = 8, 200
	var mu sync.Mutex
	seen := map[string][]string{}
	lanes := newSessionLanes(context.Background(), 3, 0, func(m *nats.Msg) {
		mu.Lock()
		seen[m.Subject] = append(seen[m.Subject], string(m.Data))
		mu.Unlock()
	})

	for i := 0; i < perSession; i++ {
		for s := 0; s < sessions; s++ {
			lanes.dispatch(fmt.Sprintf("s%d", s), laneMsg(fmt.Sprintf("s%d", s), i))
		}
	}
	lanes.wait()

	require.Len(t, seen, sessions, "every session's envelopes were handled")
	for s := 0; s < sessions; s++ {
		key := fmt.Sprintf("s%d", s)
		want := make([]string, perSession)
		for i := range want {
			want[i] = fmt.Sprint(i)
		}
		assert.Equal(t, want, seen[key], "session %s handled in publish order", key)
	}
}

func TestSessionLanes_BoundsConcurrency(t *testing.T) {
	const limit = 3
	var running, peak atomic.Int32
	lanes := newSessionLanes(context.Background(), limit, 0, func(*nats.Msg) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		running.Add(-1)
	})

	for i := 0; i < 40; i++ {
		lanes.dispatch(fmt.Sprintf("s%d", i), laneMsg("x", i))
	}
	lanes.wait()

	assert.LessOrEqual(t, peak.Load(), int32(limit), "never more handlers in flight than the limit")
	assert.Greater(t, peak.Load(), int32(1), "sessions did run concurrently")
}

func TestSessionLanes_IdleLaneIsRetired(t *testing.T) {
	lanes := newSessionLanes(context.Background(), 2, 0, func(*nats.Msg) {})
	lanes.dispatch("s", laneMsg("s", 0))
	lanes.wait()

	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	assert.Empty(t, lanes.lanes, "a drained lane is removed, so idle sessions hold no goroutine or entry")
}

// A wedged delivery must not hold its concurrency slot forever: channel-kind
// API clients are not guaranteed a timeout of their own, and enough wedged
// sessions at once would put every other session back in line.
//
// The claim needs foo to be HOLDING the only slot when bar arrives. Each
// session drains on its own goroutine and they race for the slot, so
// publishing the two back to back does not decide which one wins: when bar
// won, it was delivered at once, and the check below ran before foo had even
// started its send. So bar is published only once foo's send has begun —
// from then on bar can only be delivered after foo's deadline has cancelled
// that send and released the slot.
func TestRelay_WedgedDeliveryReleasesItsSlotAtTheDeadline(t *testing.T) {
	nc := connectNATS(t)
	bar := defaultSession()
	bar.Name = "bar"
	bar.Spec.InputChannel.NATSSubjectPrefix = "ap.session.default.bar"
	cli := fakeClientWith(t, defaultSession(), bar)

	sndr := &wedgingSender{wedge: "foo", wedging: make(chan struct{}), abandoned: make(chan struct{}, 1)}
	startRelay(t, nc, cli, &fixedResolver{s: sndr}, func(r *Relay) {
		r.MaxConcurrentSessions = 1 // one slot: foo's wedged send holds it
		r.HandleTimeout = 200 * time.Millisecond
	})

	msg := channelevents.OutboundUserMessagePayload{Text: "hi"}
	publishOut(t, nc, "default", "foo", string(channelevents.KindUserMessage), buildEnv(t, "foo", channelevents.KindUserMessage, msg))
	select {
	case <-sndr.wedging:
	case <-time.After(5 * time.Second):
		t.Fatal("foo's send never started, so there is no wedged delivery to release")
	}
	publishOut(t, nc, "default", "bar", string(channelevents.KindUserMessage), buildEnv(t, "bar", channelevents.KindUserMessage, msg))

	require.True(t, waitUntil(t, 5*time.Second, func() bool { return sndr.delivered("bar") }),
		"bar was never delivered: foo's wedged send kept the only slot")
	select {
	case <-sndr.abandoned:
	default:
		t.Fatal("foo's send was never cancelled, so its slot was not released by the deadline")
	}
}

// wedgingSender does not return from one session's first send until its
// context ends, and records every other delivery. It closes wedging when that
// send begins, and signals abandoned when its context ends. Either channel may
// be nil for a test that does not watch for it: closing a nil channel panics,
// and sending on one blocks for ever, which would hang the wedged send.
type wedgingSender struct {
	wedge     string
	wedging   chan struct{}
	abandoned chan struct{}
	mu        sync.Mutex
	wedged    bool
	got       []string
}

func (s *wedgingSender) Send(ctx context.Context, sess channelkinds.SessionInfo, _ channelevents.Envelope) (channelkinds.SubChannelSendResult, error) {
	s.mu.Lock()
	// Only the first send wedges: the failure notice that follows it arrives
	// on a fresh context, and wedging that too would hold the slot again.
	wedge := sess.Name == s.wedge && !s.wedged
	if wedge {
		s.wedged = true
	} else {
		s.got = append(s.got, sess.Name)
	}
	s.mu.Unlock()
	if !wedge {
		return channelkinds.SubChannelSendResult{}, nil
	}
	if s.wedging != nil {
		close(s.wedging)
	}
	<-ctx.Done()
	if s.abandoned != nil {
		s.abandoned <- struct{}{}
	}
	return channelkinds.SubChannelSendResult{}, ctx.Err()
}

// TestWedgingSender_WithoutChannelsReturnsAtItsDeadline holds the fixture to
// its own contract: a wedgingSender built without the channels a test watches
// for still wedges and returns at its context's end, rather than panicking on
// the close or hanging on the send.
func TestWedgingSender_WithoutChannelsReturnsAtItsDeadline(t *testing.T) {
	s := &wedgingSender{wedge: "demo-session"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	returned := make(chan error, 1)
	go func() {
		_, err := s.Send(ctx, channelkinds.SessionInfo{Name: "demo-session"}, channelevents.Envelope{})
		returned <- err
	}()
	select {
	case err := <-returned:
		assert.ErrorIs(t, err, context.DeadlineExceeded, "the wedged send ends with its context")
	case <-time.After(5 * time.Second):
		t.Fatal("the wedged send never returned after its context ended")
	}
}

func (s *wedgingSender) delivered(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.got, name)
}

// A delivery abandoned at its deadline is the failure a user most needs to
// hear about: a slow upload on a reply ends with nothing in the channel. What
// reports it — the notice and the Channel's Deliverable condition — must not
// run on the delivery's own context, which has expired by then.
func TestRelay_DeliveryAbandonedAtDeadlineIsStillReported(t *testing.T) {
	nc := connectNATS(t)
	api := fakeClientWithChannelStatus(t, defaultSession(), deliverableChannel())
	// The fake client ignores its context; a real one refuses an expired one.
	var mu sync.Mutex
	var recorded []metav1.ConditionStatus
	cli := interceptor.NewClient(api.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return c.Get(ctx, k, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if ch, ok := obj.(*spiceboxv1alpha1.Channel); ok {
				for _, cond := range ch.Status.Conditions {
					if cond.Type == spiceboxv1alpha1.ChannelConditionDeliverable {
						mu.Lock()
						recorded = append(recorded, cond.Status)
						mu.Unlock()
					}
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	sndr := &stallFirstSender{}
	startRelay(t, nc, cli, &fixedResolver{s: sndr}, withRecordDeliverability(), func(r *Relay) {
		r.HandleTimeout = 200 * time.Millisecond
	})

	for _, text := range []string{"the slow reply", "the next reply"} {
		publishOut(t, nc, "default", "foo", string(channelevents.KindUserMessage),
			buildEnv(t, "foo", channelevents.KindUserMessage, channelevents.OutboundUserMessagePayload{Text: text}))
	}

	require.True(t, waitUntil(t, 5*time.Second, func() bool { return len(sndr.sends()) >= 2 }),
		"the session's lane never moved past the abandoned delivery")
	sends := sndr.sends()
	assert.Equal(t, deliveryFailureNotice, sends[0].text, "the user is told the reply was lost")
	assert.NoError(t, sends[0].ctxErr, "the notice is sent on a live context, not the delivery's expired one")
	assert.Equal(t, "the next reply", sends[1].text, "the lane moves on to the session's next envelope")
	assert.NoError(t, sends[1].ctxErr, "the next envelope gets a deadline of its own")

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []metav1.ConditionStatus{metav1.ConditionFalse, metav1.ConditionTrue}, recorded,
		"the abandoned delivery is recorded on the Channel, then the notice that landed")
}

// stallFirstSender does not return from its first Send until the context ends,
// then records the text of every later one and whether its context was live.
type stallFirstSender struct {
	mu      sync.Mutex
	stalled bool
	got     []recordedSend
}

type recordedSend struct {
	text   string
	ctxErr error
}

func (s *stallFirstSender) Send(ctx context.Context, _ channelkinds.SessionInfo, env channelevents.Envelope) (channelkinds.SubChannelSendResult, error) {
	s.mu.Lock()
	first := !s.stalled
	s.stalled = true
	s.mu.Unlock()
	if first {
		<-ctx.Done()
		return channelkinds.SubChannelSendResult{}, ctx.Err()
	}
	var pl channelevents.OutboundUserMessagePayload
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		return channelkinds.SubChannelSendResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, recordedSend{text: pl.Text, ctxErr: ctx.Err()})
	return channelkinds.SubChannelSendResult{}, ctx.Err()
}

func (s *stallFirstSender) sends() []recordedSend {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

func TestSessionLanes_FullLaneDropsNewestAndKeepsOthersFlowing(t *testing.T) {
	release, wedged := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var handled []string
	lanes := newSessionLanes(context.Background(), 4, 3, func(m *nats.Msg) {
		if m.Subject == "stuck" && string(m.Data) == "0" {
			close(wedged)
			<-release
		}
		mu.Lock()
		handled = append(handled, m.Subject+":"+string(m.Data))
		mu.Unlock()
	})

	// Message 0 is taken off the queue and wedges; then 1-3 fill the lane to
	// its cap of 3, and 4 and 5 are dropped.
	lanes.dispatch("stuck", laneMsg("stuck", 0))
	<-wedged
	for i := 1; i <= 5; i++ {
		lanes.dispatch("stuck", laneMsg("stuck", i))
	}
	lanes.dispatch("other", laneMsg("other", 0))
	require.True(t, waitUntil(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(handled, "other:0")
	}), "another session must keep flowing past a full lane")

	lanes.mu.Lock()
	assert.Equal(t, 2, lanes.lanes["stuck"].dropped, "the two envelopes past the cap were dropped, not queued")
	lanes.mu.Unlock()

	close(release)
	lanes.wait()
	mu.Lock()
	defer mu.Unlock()
	var stuck []string
	for _, h := range handled {
		if strings.HasPrefix(h, "stuck:") {
			stuck = append(stuck, h)
		}
	}
	assert.Equal(t, []string{"stuck:0", "stuck:1", "stuck:2", "stuck:3"}, stuck,
		"what was queued is delivered in order; what was dropped never is")
}

// classByData lets a lanes test say how a full lane should treat each message
// in the message itself: "p…" is something a person waits on, "s…" is
// sheddable progress, anything else is ordinary.
func classByData(m *nats.Msg) backlogClass {
	switch {
	case strings.HasPrefix(string(m.Data), "p"):
		return backlogProtected
	case strings.HasPrefix(string(m.Data), "s"):
		return backlogSheddable
	default:
		return backlogOrdinary
	}
}

// A full lane used to drop whatever arrived next. A lane fills with per-token
// progress, and what arrives next is the reply — so the drop is now chosen by
// what the envelope is, and the session is told once that something was lost.
func TestSessionLanes_FullLaneDropsByKindAndReportsOncePerEpisode(t *testing.T) {
	const backlog = 3 // the reserve for protected envelopes is the same again
	cases := []struct {
		name string
		// Dispatched, in order, behind a wedged head-of-line envelope.
		arrivals []string
		// What is eventually handled after the head, in order.
		wantHandled []string
		wantDropped int
		wantReports int
	}{
		{
			name:        "lane never fills: nothing dropped, nothing reported",
			arrivals:    []string{"s1", "s2", "p1"},
			wantHandled: []string{"s1", "s2", "p1"},
		},
		{
			name:        "progress arrives at a lane full of progress: the oldest gives up its place to the newest",
			arrivals:    []string{"s1", "s2", "s3", "s4", "s5"},
			wantHandled: []string{"s3", "s4", "s5"},
			wantDropped: 2,
			wantReports: 1,
		},
		{
			name:        "progress arrives with no progress queued: the arrival is dropped",
			arrivals:    []string{"o1", "p1", "o2", "s1"},
			wantHandled: []string{"o1", "p1", "o2"},
			wantDropped: 1,
			wantReports: 1,
		},
		{
			name:        "reply arrives at a lane full of progress: the oldest progress gives up its place",
			arrivals:    []string{"s1", "s2", "s3", "p1"},
			wantHandled: []string{"s2", "s3", "p1"},
			wantDropped: 1,
			wantReports: 1,
		},
		{
			name:        "ordinary envelope arrives at a lane holding progress: progress goes, not the arrival",
			arrivals:    []string{"o1", "s1", "o2", "o3"},
			wantHandled: []string{"o1", "o2", "o3"},
			wantDropped: 1,
			wantReports: 1,
		},
		{
			name:        "ordinary envelope arrives with no progress queued: the arrival is dropped",
			arrivals:    []string{"o1", "p1", "o2", "o3"},
			wantHandled: []string{"o1", "p1", "o2"},
			wantDropped: 1,
			wantReports: 1,
		},
		{
			name:        "reply arrives with no progress queued: admitted past the cap, nothing dropped",
			arrivals:    []string{"o1", "o2", "o3", "p1", "p2", "p3"},
			wantHandled: []string{"o1", "o2", "o3", "p1", "p2", "p3"},
		},
		{
			name:        "reply arrives with the reserve spent too: dropped, and reported",
			arrivals:    []string{"p1", "p2", "p3", "p4", "p5", "p6", "p7"},
			wantHandled: []string{"p1", "p2", "p3", "p4", "p5", "p6"},
			wantDropped: 1,
			wantReports: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release, wedged := make(chan struct{}), make(chan struct{})
			var mu sync.Mutex
			var handled, reports []string
			lanes := newSessionLanes(context.Background(), 2, backlog, func(m *nats.Msg) {
				if string(m.Data) == "head" {
					close(wedged)
					<-release
					return
				}
				mu.Lock()
				handled = append(handled, string(m.Data))
				mu.Unlock()
			})
			lanes.classify = classByData
			lanes.onOverflow = func(key string) {
				mu.Lock()
				// Recorded with what had been handled by then, to show the
				// report is made ahead of the surviving backlog.
				reports = append(reports, fmt.Sprintf("%s after %d", key, len(handled)))
				mu.Unlock()
			}

			lanes.dispatch("sess", &nats.Msg{Subject: "sess", Data: []byte("head")})
			<-wedged
			for _, a := range tc.arrivals {
				lanes.dispatch("sess", &nats.Msg{Subject: "sess", Data: []byte(a)})
			}
			lanes.mu.Lock()
			dropped := lanes.lanes["sess"].dropped
			lanes.mu.Unlock()
			close(release)
			lanes.wait()

			assert.Equal(t, tc.wantDropped, dropped, "envelopes dropped")
			assert.Equal(t, tc.wantHandled, handled, "what survived is delivered in arrival order")
			require.Len(t, reports, tc.wantReports, "one report per overflow episode, however many were dropped")
			if tc.wantReports > 0 {
				assert.Equal(t, "sess after 0", reports[0], "the session hears of the loss before the surviving backlog")
			}
		})
	}
}

// The growth line names a session whose queue is GROWING. A full lane that
// admits newer progress by evicting older progress stays at its cap, so with a
// cap that is a multiple of laneBacklogWarnEvery — the default is — counting
// the queue after every admission logged once per token for the whole
// overflow. Growth into the protected reserve is real growth and still logs.
func TestSessionLanes_BacklogGrowthIsLoggedOnlyWhenTheQueueGrows(t *testing.T) {
	const backlog = laneBacklogWarnEvery
	logger, logged := captureLogSink(t)
	growthLines := func() int { return strings.Count(logged(), "session backlog growing") }

	release, wedged := make(chan struct{}), make(chan struct{})
	lanes := newSessionLanes(log.IntoContext(context.Background(), logger), 1, backlog, func(m *nats.Msg) {
		if string(m.Data) == "head" {
			close(wedged)
			<-release
		}
	})
	lanes.classify = classByData
	dispatch := func(prefix string, n int) {
		for i := 0; i < n; i++ {
			lanes.dispatch("sess", &nats.Msg{Subject: "sess", Data: []byte(fmt.Sprintf("%s%d", prefix, i))})
		}
	}
	lanes.dispatch("sess", &nats.Msg{Subject: "sess", Data: []byte("head")})
	<-wedged

	dispatch("s", backlog)
	require.Equal(t, 1, growthLines(), "filling the lane to its cap is growth, logged once")

	dispatch("s", 3*backlog)
	assert.Equal(t, 1, growthLines(), "progress evicting progress at the cap is not growth, and logs nothing more")

	// Protected arrivals first evict every queued sheddable (no growth), then
	// grow the queue into the reserve up to twice the cap.
	dispatch("p", 2*backlog)
	assert.Equal(t, 2, growthLines(), "growing into the protected reserve is growth, and is logged")

	close(release)
	lanes.wait()
}

// One report per EPISODE, not per lane lifetime: a lane that recovers and
// overflows again has lost something new, and says so again.
func TestSessionLanes_OverflowIsReportedAgainAfterTheLaneRecovers(t *testing.T) {
	step := make(chan struct{})
	var reports atomic.Int32
	lanes := newSessionLanes(context.Background(), 1, 2, func(*nats.Msg) { <-step })
	lanes.onOverflow = func(string) { reports.Add(1) }
	msg := func() *nats.Msg { return &nats.Msg{Subject: "sess"} }
	queued := func() int {
		lanes.mu.Lock()
		defer lanes.mu.Unlock()
		return len(lanes.lanes["sess"].pending)
	}

	// One in flight, two queued (the cap), and two more dropped.
	for i := 0; i < 5; i++ {
		if i == 1 {
			require.True(t, waitUntil(t, 5*time.Second, func() bool { return queued() == 0 }), "head taken off the queue")
		}
		lanes.dispatch("sess", msg())
	}
	step <- struct{}{} // finish the head; the report is made, then the next is taken
	require.True(t, waitUntil(t, 5*time.Second, func() bool { return reports.Load() == 1 && queued() == 1 }),
		"first episode reported once, and the lane drained to half its cap")

	// Fill it again: one queued already, one more fits, two are dropped.
	for i := 0; i < 3; i++ {
		lanes.dispatch("sess", msg())
	}
	close(step)
	lanes.wait()
	assert.Equal(t, int32(2), reports.Load(), "the second episode is reported too")
}

// End to end through the relay, with the kinds a real lane fills with: stream
// deltas queue behind a slow delivery until the lane is full, and then the
// reply arrives. The reply must be delivered, and the channel told that
// something was skipped.
func TestRelay_FullBacklogShedsProgressNotTheReplyAndTellsTheChannel(t *testing.T) {
	nc := connectNATS(t)
	cli := fakeClientWith(t, defaultSession())
	sndr := &gatedTextSender{entered: make(chan struct{}), release: make(chan struct{})}
	resolver := &fixedResolver{s: sndr}
	r := startRelay(t, nc, cli, resolver, func(r *Relay) { r.MaxLaneBacklog = 2 })

	reply := func(text string) {
		publishOut(t, nc, "default", "foo", string(channelevents.KindUserMessage),
			buildEnv(t, "foo", channelevents.KindUserMessage, channelevents.OutboundUserMessagePayload{Text: text}))
	}
	reply("first reply")
	<-sndr.entered // in flight, holding the lane
	for i := 0; i < 3; i++ {
		publishOut(t, nc, "default", "foo", string(channelevents.KindAssistantStreamDelta),
			buildEnv(t, "foo", channelevents.KindAssistantStreamDelta,
				channelevents.AssistantStreamDeltaPayload{EventType: "text_delta"}))
	}
	reply("final reply")
	require.True(t, waitUntil(t, 5*time.Second, func() bool {
		r.lanes.mu.Lock()
		defer r.lanes.mu.Unlock()
		ln := r.lanes.lanes["default/foo"]
		return ln != nil && ln.dropped == 2
	}), "one delta evicted for a newer delta and one for the reply")
	close(sndr.release)

	require.True(t, waitUntil(t, 5*time.Second, func() bool { return len(sndr.texts()) >= 3 }),
		"the reply queued behind a full backlog was never delivered")
	assert.Equal(t, []string{"first reply", backlogOverflowNotice().Args().Lead, "final reply"}, sndr.texts(),
		"the channel is told once that updates were skipped, and the reply still arrives")
	assert.Equal(t,
		[]channelevents.Kind{channelevents.KindUserMessage, channelevents.KindInteractionRequest, channelevents.KindUserMessage},
		sndr.kinds(),
		"the notice goes out as a notice: sent as a user_message it would be taken for the agent's reply")
	assert.Equal(t, []string{"interaction"}, resolver.calls(),
		"and through the interaction sub-channel, where every other notice is rendered")
}

// The event that ends a stream is not progress. A kind that streams a reply
// into a message it later edits finalises that message on "stop", so a lane
// that shed the stop along with the deltas left the reply misplaced. It
// arrives last, behind the deltas that filled the lane, which made it the
// likeliest envelope of all to be dropped.
func TestRelay_FullBacklogKeepsTheEventThatEndsAStream(t *testing.T) {
	nc := connectNATS(t)
	cli := fakeClientWith(t, defaultSession())
	sndr := &gatedTextSender{entered: make(chan struct{}), release: make(chan struct{})}
	sink := &captureSink{}
	r := startRelay(t, nc, cli, &fixedResolver{s: sndr, sink: sink}, func(r *Relay) { r.MaxLaneBacklog = 2 })

	delta := func(pl channelevents.AssistantStreamDeltaPayload) {
		publishOut(t, nc, "default", "foo", string(channelevents.KindAssistantStreamDelta),
			buildEnv(t, "foo", channelevents.KindAssistantStreamDelta, pl))
	}
	publishOut(t, nc, "default", "foo", string(channelevents.KindUserMessage),
		buildEnv(t, "foo", channelevents.KindUserMessage, channelevents.OutboundUserMessagePayload{Text: "first reply"}))
	<-sndr.entered // in flight, holding the lane
	for _, text := range []string{"a", "b", "c"} {
		delta(channelevents.AssistantStreamDeltaPayload{EventType: "text_delta", Text: text})
	}
	delta(channelevents.AssistantStreamDeltaPayload{EventType: "stop"})
	require.True(t, waitUntil(t, 5*time.Second, func() bool {
		r.lanes.mu.Lock()
		defer r.lanes.mu.Unlock()
		ln := r.lanes.lanes["default/foo"]
		return ln != nil && ln.dropped == 2
	}), "the lane overflowed: one delta evicted for a newer delta and one for the stop")
	close(sndr.release)
	r.lanes.wait()

	var got []string
	sink.mu.Lock()
	for _, env := range sink.got {
		var pl channelevents.AssistantStreamDeltaPayload
		require.NoError(t, json.Unmarshal(env.Payload, &pl), "decode delivered delta")
		got = append(got, pl.EventType+":"+pl.Text)
	}
	sink.mu.Unlock()
	assert.Equal(t, []string{"text_delta:c", "stop:"}, got,
		"the newest delta and the stop survive; older deltas are what the full lane gave up")
}

// Being a sheddable KIND is not enough to be shed: two of them also carry the
// event that ends what the rest were progress towards.
func TestBacklogClassOf_ShedsProgressButNotTheEventThatEndsIt(t *testing.T) {
	cases := []struct {
		name    string
		kind    channelevents.Kind
		payload any
		want    backlogClass
	}{
		{
			name:    "stream text_delta: superseded by the reply, shed",
			kind:    channelevents.KindAssistantStreamDelta,
			payload: channelevents.AssistantStreamDeltaPayload{EventType: "text_delta", Text: "hi"},
			want:    backlogSheddable,
		},
		{
			name:    "stream stop: the reply is placed by it, protected like the reply",
			kind:    channelevents.KindAssistantStreamDelta,
			payload: channelevents.AssistantStreamDeltaPayload{EventType: "stop"},
			want:    backlogProtected,
		},
		{
			name:    "stream tool_use_start: a marker, not superseded text, not shed",
			kind:    channelevents.KindAssistantStreamDelta,
			payload: channelevents.AssistantStreamDeltaPayload{EventType: "tool_use_start", ToolName: "t"},
			want:    backlogOrdinary,
		},
		{
			name:    "stream tool_use_stop: a marker, not shed",
			kind:    channelevents.KindAssistantStreamDelta,
			payload: channelevents.AssistantStreamDeltaPayload{EventType: "tool_use_stop"},
			want:    backlogOrdinary,
		},
		{
			name:    "stream event type nobody has classified: not shed",
			kind:    channelevents.KindAssistantStreamDelta,
			payload: channelevents.AssistantStreamDeltaPayload{EventType: "something_new"},
			want:    backlogOrdinary,
		},
		{
			name:    "operation_activity snapshot: replaced by the next, shed",
			kind:    channelevents.KindOperationActivity,
			payload: channelevents.OperationActivityPayload{CompactLine: "working"},
			want:    backlogSheddable,
		},
		{
			name:    "operation_activity cleared: the last of its run, not shed",
			kind:    channelevents.KindOperationActivity,
			payload: channelevents.OperationActivityPayload{Cleared: true},
			want:    backlogOrdinary,
		},
		{
			name:    "turn_progress: a snapshot with no final form, shed",
			kind:    channelevents.KindTurnProgress,
			payload: channelevents.TurnProgressPayload{Seq: 3},
			want:    backlogSheddable,
		},
		{
			name:    "tool_activity: a watchdog tick, shed",
			kind:    channelevents.KindToolActivity,
			payload: channelevents.ToolActivityPayload{Tool: "t"},
			want:    backlogSheddable,
		},
		{
			name:    "tool_progress: its Done is never repeated, not shed",
			kind:    channelevents.KindToolProgress,
			payload: channelevents.ToolProgressPayload{CallID: "c"},
			want:    backlogOrdinary,
		},
		{
			name:    "user_message: the reply, protected",
			kind:    channelevents.KindUserMessage,
			payload: channelevents.OutboundUserMessagePayload{Text: "hi"},
			want:    backlogProtected,
		},
	}
	subjectFor := func(kind channelevents.Kind) string {
		return channelevents.SubjectOut(channelevents.SubjectPrefix("default", "foo"), kind)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(buildEnv(t, "foo", tc.kind, tc.payload))
			require.NoError(t, err, "marshal envelope")
			assert.Equal(t, tc.want, backlogClassOf(&nats.Msg{Subject: subjectFor(tc.kind), Data: data}))
		})
	}

	t.Run("stream delta whose body does not decode: not shed", func(t *testing.T) {
		assert.Equal(t, backlogOrdinary, backlogClassOf(&nats.Msg{
			Subject: subjectFor(channelevents.KindAssistantStreamDelta), Data: []byte("{not json"),
		}))
	})
}

// gatedTextSender blocks its first Send until released and records the kind
// of every envelope it is handed, with its text: a user message's own, or a
// notice's lead.
type gatedTextSender struct {
	entered, release chan struct{}
	once             sync.Once
	mu               sync.Mutex
	got              []string
	gotKinds         []channelevents.Kind
}

func (s *gatedTextSender) Send(_ context.Context, _ channelkinds.SessionInfo, env channelevents.Envelope) (channelkinds.SubChannelSendResult, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	var pl struct {
		Text string `json:"text"`
		Lead string `json:"lead"`
	}
	if err := json.Unmarshal(env.Payload, &pl); err != nil {
		return channelkinds.SubChannelSendResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, pl.Text+pl.Lead)
	s.gotKinds = append(s.gotKinds, env.Kind)
	return channelkinds.SubChannelSendResult{}, nil
}

func (s *gatedTextSender) texts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

func (s *gatedTextSender) kinds() []channelevents.Kind {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.gotKinds)
}

func TestSessionLanes_WaitCtxBoundedByContext(t *testing.T) {
	release := make(chan struct{})
	lanes := newSessionLanes(context.Background(), 1, 0, func(*nats.Msg) { <-release })
	lanes.dispatch("s", laneMsg("s", 0))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, lanes.waitCtx(ctx), context.DeadlineExceeded, "a busy lane outlasting ctx reports ctx's error")

	close(release)
	assert.NoError(t, lanes.waitCtx(context.Background()), "and returns cleanly once the lane drains")
}

// Shutdown cancels the process's root context — the one the relay was started
// with — before Stop runs. A queued or in-flight delivery must not be cut off
// by that: it is still owed to the user, and Stop's own context is what bounds
// how long shutdown waits for it.
func TestRelay_RootContextCancelDoesNotCutOffDelivery(t *testing.T) {
	nc := connectNATS(t)
	cli := fakeClientWith(t, defaultSession())
	sndr := &gatedSender{entered: make(chan struct{}), release: make(chan struct{})}
	r := &Relay{NC: nc, K8s: cli, Senders: &fixedResolver{s: sndr}}
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	require.NoError(t, r.Start(rootCtx), "Relay.Start")

	publishOut(t, nc, "default", "foo", string(channelevents.KindUserMessage),
		buildEnv(t, "foo", channelevents.KindUserMessage, channelevents.OutboundUserMessagePayload{Text: "hi"}))
	<-sndr.entered

	cancelRoot() // SIGTERM: the root context goes first
	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stopped <- r.Stop(ctx)
	}()
	close(sndr.release)

	require.NoError(t, <-stopped, "Stop drains within its own grace period")
	assert.NoError(t, sndr.ctxErr, "the delivery's context outlived the root context's cancellation")
}

// gatedSender blocks its first Send until released, then records whether the
// context it was handed had been cancelled by then.
type gatedSender struct {
	entered, release chan struct{}
	once             sync.Once
	ctxErr           error
}

func (s *gatedSender) Send(ctx context.Context, _ channelkinds.SessionInfo, _ channelevents.Envelope) (channelkinds.SubChannelSendResult, error) {
	first := false
	s.once.Do(func() { first = true; close(s.entered) })
	if first {
		<-s.release
		s.ctxErr = ctx.Err()
	}
	return channelkinds.SubChannelSendResult{}, ctx.Err()
}
