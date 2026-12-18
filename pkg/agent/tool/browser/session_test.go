package browser

import (
	"context"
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

	s.mu.Lock()
	err := s.ensureConnected()
	s.mu.Unlock()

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
