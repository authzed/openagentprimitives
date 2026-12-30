package browser

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingAllocator replaces a Session's allocator with one that counts calls
// and hands back an already-cancelled context, so every connect attempt fails
// fast without a real Chrome.
func countingAllocator(t *testing.T, s *Session) *int {
	t.Helper()
	calls := 0
	s.newAllocator = func(parent context.Context) (context.Context, context.CancelFunc) {
		calls++
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx, cancel
	}
	return &calls
}

// TestEnsureConnectedReconnectsAfterContextLoss pins that a session whose
// browser context was cancelled underneath it (chromedp cancels it when the
// websocket to the gate drops) attempts a fresh connection instead of
// short-circuiting on the stale "connected" flag.
func TestEnsureConnectedReconnectsAfterContextLoss(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "tok")
	calls := countingAllocator(t, s)

	stale, staleCancel := context.WithCancel(context.Background())
	staleCancel()
	staleClosed := false
	s.rootCtx, s.rootStop = context.WithCancel(context.Background())
	s.browseCtx = stale
	s.browseCl = func() { staleClosed = true }
	s.allocStop = func() {}
	s.connected = true
	s.refs = map[string]refEntry{"e4": {backendNodeID: 40, role: "text"}}

	s.mu.Lock()
	err := s.ensureConnected()
	s.mu.Unlock()

	assert.Empty(t, s.refs, "the lost page's refs are dropped")
	assert.True(t, s.pageLost, "dropping a live connection marks the page lost")
	require.Error(t, err, "the stub allocator cannot connect, so the reconnect must fail loudly")
	assert.Contains(t, err.Error(), "connecting to browser gate")
	assert.Positive(t, *calls, "a session with a cancelled browser context must attempt a reconnect")
	assert.True(t, staleClosed, "the stale browser context's cancel func must be released")
	assert.False(t, s.connected, "a failed reconnect must leave the session disconnected")
}

// TestEnsureConnectedKeepsLiveConnection pins the other half: a live
// connection is reused without dialing again.
func TestEnsureConnectedKeepsLiveConnection(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "tok")
	calls := countingAllocator(t, s)

	live, liveCancel := context.WithCancel(context.Background())
	t.Cleanup(liveCancel)
	s.browseCtx = live
	s.connected = true

	s.mu.Lock()
	err := s.ensureConnected()
	s.mu.Unlock()

	require.NoError(t, err)
	assert.Zero(t, *calls, "a live connection must not be re-dialed")
}

// TestPageLostRefusesPageOperationsUntilNavigate pins that after the browser
// connection was reset, every page operation tells the agent the page was lost
// instead of reading the fresh blank tab, and navigate is still allowed.
func TestPageLostRefusesPageOperationsUntilNavigate(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "tok")
	live, liveCancel := context.WithCancel(context.Background())
	t.Cleanup(liveCancel)
	s.browseCtx = live
	s.connected = true
	s.pageLost = true

	for _, tc := range []struct {
		op   string
		args string
	}{
		{op: "read", args: `{}`},
		{op: "find", args: `{"text":"x"}`},
		{op: "follow", args: `{"ref":"e1"}`},
		{op: "scroll", args: `{"direction":"down"}`},
		{op: "back", args: `{}`},
		{op: "wait_for", args: `{"text":"x","timeout_seconds":1}`},
		{op: "screenshot", args: `{}`},
	} {
		t.Run(tc.op+": refused with a call to navigate", func(t *testing.T) {
			tool := &browserTool{name: "web_" + tc.op, op: tc.op, sess: s}
			res, err := tool.Execute(context.Background(), []byte(tc.args), nil)
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Contains(t, res.Content, "call navigate first")
		})
	}

	var ran bool
	require.NoError(t, s.do(context.Background(), shortTimeout, func(context.Context) error { ran = true; return nil }),
		"navigate's path is not refused")
	assert.True(t, ran)
}

// TestCaptureRedactedRefusedWhenPageLost pins that an approval screenshot taken
// after the browser connection was reset fails, so the request says the page
// could not be captured instead of linking a picture of the fresh blank tab.
func TestCaptureRedactedRefusedWhenPageLost(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "tok")
	live, liveCancel := context.WithCancel(context.Background())
	t.Cleanup(liveCancel)
	s.browseCtx = live
	s.connected = true
	s.pageLost = true

	shot, err := s.CaptureRedacted(context.Background())
	require.ErrorIs(t, err, errPageLost)
	assert.Nil(t, shot, "a refused capture must return no bytes")
}

// TestPageLostRefusesActingOperationsUntilNavigate pins the same refusal for
// the operations that act on the open page. A ref-taking action must say the
// page was lost rather than that its ref is stale, and press, which takes no
// ref, must not send its keystroke to the fresh blank tab.
func TestPageLostRefusesActingOperationsUntilNavigate(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "tok")
	live, liveCancel := context.WithCancel(context.Background())
	t.Cleanup(liveCancel)
	s.browseCtx = live
	s.connected = true
	s.pageLost = true
	s.refs = map[string]refEntry{"e1": {backendNodeID: 10, role: "button"}}

	for _, tc := range []struct {
		op   string
		args string
	}{
		{op: "press", args: `{"key":"Enter"}`},
		{op: "click", args: `{"ref":"e1"}`},
		{op: "type", args: `{"ref":"e1","text":"hello"}`},
		{op: "select", args: `{"ref":"e1","option":"a"}`},
		{op: "submit", args: `{"ref":"e1"}`},
	} {
		t.Run(tc.op+": refused with a call to navigate", func(t *testing.T) {
			tool := &browserTool{name: "web_" + tc.op, op: tc.op, sess: s}
			res, err := tool.Execute(context.Background(), []byte(tc.args), nil)
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Contains(t, res.Content, "call navigate first")
		})
	}

	t.Run("human-step code entry: refused with a call to navigate", func(t *testing.T) {
		tool := &browserTool{name: "web_request_human_step", op: requestHumanStepOp, sess: s}
		res := tool.typeHumanCode(context.Background(), "e1", "123456", "")
		assert.True(t, res.IsError)
		assert.Contains(t, res.Content, "call navigate first")
		assert.NotContains(t, res.Content, "123456", "the code never reaches the result")
	})
}

// TestFreshSessionRefusesPageOperationsBeforeNavigate pins that a newly built
// Session (a fresh runner process, or one built for a recreated browser pod)
// has no page open: every page operation refuses and points at navigate, rather
// than reading the blank tab as if it were the page the agent had open.
func TestFreshSessionRefusesPageOperationsBeforeNavigate(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "tok")
	live, liveCancel := context.WithCancel(context.Background())
	t.Cleanup(liveCancel)
	s.browseCtx = live
	s.connected = true

	for _, tc := range []struct {
		op   string
		args string
	}{
		{op: "read", args: `{}`},
		{op: "find", args: `{"text":"x"}`},
		{op: "follow", args: `{"ref":"e1"}`},
		{op: "scroll", args: `{"direction":"down"}`},
		{op: "back", args: `{}`},
		{op: "wait_for", args: `{"ref":"e1","timeout_seconds":1}`},
		{op: "screenshot", args: `{}`},
		{op: "press", args: `{"key":"Enter"}`},
		{op: "click", args: `{"ref":"e1"}`},
		{op: "type", args: `{"ref":"e1","text":"hello"}`},
		{op: "select", args: `{"ref":"e1","option":"a"}`},
		{op: "submit", args: `{"ref":"e1"}`},
	} {
		t.Run(tc.op+": refused before any navigate", func(t *testing.T) {
			tool := &browserTool{name: "web_" + tc.op, op: tc.op, sess: s}
			res, err := tool.Execute(context.Background(), []byte(tc.args), nil)
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Contains(t, res.Content, "call navigate first")
		})
	}
}

// TestConnectErrorDoesNotLeakToken pins that a failed connect, whose underlying
// url.Error quotes the /json/version?t=<token> URL, never carries the gate token
// into the error that becomes a tool result.
func TestConnectErrorDoesNotLeakToken(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "SECRET-TOKEN")
	t.Cleanup(s.Close)

	s.mu.Lock()
	err := s.ensureConnected()
	s.mu.Unlock()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "connecting to browser gate")
	assert.NotContains(t, err.Error(), "SECRET-TOKEN")
	for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
		assert.NotContains(t, e.Error(), "SECRET-TOKEN", "no wrapped error carries the token")
	}

	tool := &browserTool{name: "web_read", op: "read", sess: s}
	res, execErr := tool.Execute(context.Background(), []byte(`{}`), nil)
	require.NoError(t, execErr)
	assert.True(t, res.IsError)
	assert.NotContains(t, res.Content, "SECRET-TOKEN", "the tool result never carries the token")
}

// TestReadBrowserIDRedactsTheGateToken pins that a failed instance-id read,
// whose url.Error quotes the /json/version?t=<token> URL, never carries the
// gate token into the error maybeInject logs.
func TestReadBrowserIDRedactsTheGateToken(t *testing.T) {
	s := newSession("http://127.0.0.1:1", "SECRET-GATE-TOKEN")

	_, err := s.readBrowserID(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read browser version")
	assert.NotContains(t, err.Error(), "SECRET-GATE-TOKEN")
	assert.Nil(t, errors.Unwrap(err), "no wrapped error carries the token")

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.readBrowserID(cancelled)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET-GATE-TOKEN", "a cancelled read is redacted too")
}
