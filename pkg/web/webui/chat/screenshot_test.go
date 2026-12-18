package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/browser"
)

const (
	shotApprover    = "user:approver@example.com"
	shotParticipant = "user:participant@example.com"
	shotStranger    = "user:stranger@example.com"
	shotBroken      = "user:broken@example.com"
)

var shotSess = channelevents.SessionRef{Namespace: "ns", Name: "s"}

func shotLink() string {
	return channelevents.InteractionScreenshotURL("https://webd.example", shotSess, "req-shot-1")
}

func shotRequest() channelevents.InteractionRequestPayload {
	return channelevents.InteractionRequestPayload{
		AgentSessionRef: shotSess, Category: categories.PlanPhase, RequestRef: "req-shot-1", Lead: "Approve acting on example.com?",
		Audience:      channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
		ScreenshotURL: shotLink(),
	}
}

// shotStanding answers as the decision pipe would: only the approver may
// decide; one viewer's check cannot be answered.
func shotStanding(_ context.Context, _ channelevents.InteractionRequestPayload, subject string) (string, error) {
	switch subject {
	case shotApprover:
		return "", nil
	case shotBroken:
		return "", errors.New("spicedb unavailable")
	default:
		return "you are not authorized to decide this request", nil
	}
}

// viewerTestSink records every byte a real websocket sink would write: the
// pre-marshaled broadcast frames, and each typed event marshaled the way
// wsSink.Emit marshals it.
type viewerTestSink struct {
	subject string
	mu      sync.Mutex
	frames  []string
}

func (s *viewerTestSink) viewer() string { return s.subject }
func (s *viewerTestSink) Close()         {}
func (s *viewerTestSink) emitFrame(frame []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frames = append(s.frames, string(frame))
}

func (s *viewerTestSink) Emit(msg any) {
	frame, ok := toFrame(msg)
	if !ok {
		return
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	s.emitFrame(raw)
}

func (s *viewerTestSink) all() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.frames, "\n")
}

func TestSessionEmit_ScreenshotLinkReachesOnlyAViewerWhoCanDecide(t *testing.T) {
	entry := newSessionEntry("ns", "s", "user:owner@example.com")
	entry.logger = logr.Discard()
	entry.screenshotStanding = shotStanding
	sinks := map[string]*viewerTestSink{}
	for _, v := range []string{shotApprover, shotParticipant, shotStranger, shotBroken} {
		sinks[v] = &viewerTestSink{subject: v}
		require.True(t, entry.attach(sinks[v]))
	}

	entry.Emit(browser.MsgInteractionRequest{Session: browser.SessionRef{Namespace: "ns", Name: "s"}, Payload: shotRequest()})

	require.Eventually(t, func() bool { return strings.Contains(sinks[shotApprover].all(), "interaction_screenshot") },
		5*time.Second, 10*time.Millisecond, "the approver's tab is sent the link")
	approver := sinks[shotApprover].all()
	assert.Contains(t, approver, `"type":"interaction_request"`)
	assert.Contains(t, approver, `"type":"interaction_screenshot"`)

	// Give any (wrong) late send to the others time to land before asserting
	// it did not.
	time.Sleep(200 * time.Millisecond)
	for _, v := range []string{shotParticipant, shotStranger, shotBroken} {
		got := sinks[v].all()
		assert.Contains(t, got, `"type":"interaction_request"`, "%s still sees the request card", v)
		assert.NotContains(t, got, "interaction-screenshot", "%s must receive no screenshot link in any frame", v)
		assert.NotContains(t, got, "interaction_screenshot", "%s must receive no screenshot frame", v)
	}
	// The broadcast frame itself carries no link, to anyone.
	firstApproverFrame := strings.SplitN(approver, "\n", 2)[0]
	assert.NotContains(t, firstApproverFrame, "interaction-screenshot", "the shared request frame never carries the link")
}

func TestSessionEmit_NoStandingCheckConfiguredShowsNobodyTheLink(t *testing.T) {
	entry := newSessionEntry("ns", "s", "user:owner@example.com")
	entry.logger = logr.Discard()
	sink := &viewerTestSink{subject: shotApprover}
	require.True(t, entry.attach(sink))

	entry.Emit(browser.MsgInteractionRequest{Session: browser.SessionRef{Namespace: "ns", Name: "s"}, Payload: shotRequest()})
	time.Sleep(200 * time.Millisecond)
	assert.NotContains(t, sink.all(), "interaction-screenshot")
}

func TestWithViewerScreenshots_HistoryCardsPerViewer(t *testing.T) {
	stripped := shotRequest()
	stripped.ScreenshotURL = ""
	items := []timelineEntry{{Kind: "interaction", InteractionRequest: &stripped, ScreenshotURL: shotLink()}}
	d := &fakeDeps{screenshotStanding: shotStanding}

	cases := []struct {
		name     string
		subject  string
		wantLink bool
	}{
		{name: "approver: the card carries the link", subject: shotApprover, wantLink: true},
		{name: "participant who cannot decide: no link anywhere in the JSON", subject: shotParticipant},
		{name: "someone outside the session: no link", subject: shotStranger},
		{name: "standing cannot be evaluated: no link", subject: shotBroken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := withViewerScreenshots(context.Background(), d, items, tc.subject)
			raw, err := json.Marshal(messagesResponse{Timeline: got})
			require.NoError(t, err)
			if tc.wantLink {
				assert.Equal(t, shotLink(), got[0].InteractionRequest.ScreenshotURL)
			} else {
				assert.NotContains(t, string(raw), "interaction-screenshot")
			}
		})
	}
	assert.Empty(t, items[0].InteractionRequest.ScreenshotURL, "the shared history is never modified for one viewer")
}

// History cards are checked in parallel, up to a bound: a page of cards does
// not wait on one standing check after another.
func TestWithViewerScreenshots_ChecksCardsInParallelUpToABound(t *testing.T) {
	const cards = 24
	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	d := &fakeDeps{screenshotStanding: func(ctx context.Context, _ channelevents.InteractionRequestPayload, _ string) (string, error) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		inFlight.Add(-1)
		return "", nil
	}}
	items := make([]timelineEntry, cards)
	for i := range items {
		req := shotRequest()
		req.ScreenshotURL = ""
		items[i] = timelineEntry{Kind: "interaction", InteractionRequest: &req, ScreenshotURL: shotLink()}
	}
	done := make(chan []timelineEntry, 1)
	go func() { done <- withViewerScreenshots(context.Background(), d, items, shotApprover) }()

	require.Eventually(t, func() bool { return peak.Load() >= 4 }, 5*time.Second, 5*time.Millisecond,
		"several cards are checked at once")
	close(release)
	got := <-done
	assert.LessOrEqual(t, int(peak.Load()), screenshotStandingParallelism, "never more than the bound at once")
	for _, it := range got {
		assert.Equal(t, shotLink(), it.InteractionRequest.ScreenshotURL)
	}
}

// A viewer's live standing check stops when the chat session ends.
func TestSessionEmit_StandingCheckEndsWithTheSession(t *testing.T) {
	entry := newSessionEntry("ns", "s", "user:owner@example.com")
	entry.logger = logr.Discard()
	ctx, cancel := context.WithCancel(context.Background())
	entry.ctx = ctx
	entry.stop = cancel
	ended := make(chan struct{})
	entry.screenshotStanding = func(c context.Context, _ channelevents.InteractionRequestPayload, _ string) (string, error) {
		<-c.Done()
		close(ended)
		return "", c.Err()
	}
	require.True(t, entry.attach(&viewerTestSink{subject: shotApprover}))
	entry.Emit(browser.MsgInteractionRequest{Session: browser.SessionRef{Namespace: "ns", Name: "s"}, Payload: shotRequest()})

	entry.stop()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the standing check outlived the session")
	}
}
