package installcmd

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtendableTimeout_FiresWithDeadlineExceeded confirms an un-reset window
// times out and reports context.DeadlineExceeded (so the readiness loop still
// treats it as "offer keep-waiting", not a hard Ctrl-C stop).
func TestExtendableTimeout_FiresWithDeadlineExceeded(t *testing.T) {
	ctx, _, cancel := newExtendableTimeout(context.Background(), 20*time.Millisecond)
	t.Cleanup(cancel)

	select {
	case <-ctx.Done():
		assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("extendable timeout never fired")
	}
}

// TestExtendableTimeout_ResetExtendsWindow is the regression for the post-AI-fix
// "context deadline exceeded": resetting before the window elapses must restart
// the clock, so the context is still live well past the original deadline.
//
// It runs on synctest's fake clock. The claim is about where the deadline sits
// relative to the reset, and on a real clock a sleep that overshoots — which is
// all a loaded machine needs to do — moves the checks past the very deadline
// they are meant to land before.
func TestExtendableTimeout_ResetExtendsWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 40 * time.Millisecond
		ctx, reset, cancel := newExtendableTimeout(context.Background(), window)
		defer cancel()

		// Simulate a long interactive fix session, resetting on the way out.
		time.Sleep(25 * time.Millisecond)
		reset()

		// Past the ORIGINAL deadline it must still be live (reset pushed it out).
		time.Sleep(30 * time.Millisecond) // 55ms total > 40ms original
		synctest.Wait()
		require.NoError(t, ctx.Err(), "reset must extend the window past the original deadline")

		// The fresh window is a full one, measured from the reset: live one
		// tick before it closes...
		time.Sleep(window - 30*time.Millisecond - time.Nanosecond)
		synctest.Wait()
		require.NoError(t, ctx.Err(), "the reset window must run its full length")

		// ...and it still fires when it does.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded, "the reset window must still expire")
	})
}

// TestExtendableTimeout_PropagatesParentCancel proves SIGINT (modeled as parent
// cancel) still tears the context down promptly.
func TestExtendableTimeout_PropagatesParentCancel(t *testing.T) {
	parent, parentCancel := context.WithCancel(context.Background())
	ctx, _, cancel := newExtendableTimeout(parent, time.Hour)
	t.Cleanup(cancel)

	parentCancel()
	select {
	case <-ctx.Done():
		assert.ErrorIs(t, ctx.Err(), context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("parent cancellation did not propagate")
	}
}

// TestExtendableTimeout_ResetAfterDoneIsNoop ensures a reset arriving after the
// window already fired does not resurrect the context.
func TestExtendableTimeout_ResetAfterDoneIsNoop(t *testing.T) {
	ctx, reset, cancel := newExtendableTimeout(context.Background(), 10*time.Millisecond)
	t.Cleanup(cancel)

	<-ctx.Done()
	reset() // must not un-cancel
	assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

// TestExtendableTimeout_ValueDelegates confirms context values (external-tool
// timeout, the reset handle) still resolve through the extendable context, and
// that withDeadlineReset/resetInstallDeadline round-trip.
func TestExtendableTimeout_ValueDelegates(t *testing.T) {
	type k struct{}
	parent := context.WithValue(context.Background(), k{}, "v")
	ctx, reset, cancel := newExtendableTimeout(parent, time.Hour)
	t.Cleanup(cancel)
	require.Equal(t, "v", ctx.Value(k{}), "parent values must delegate through")

	// resetInstallDeadline finds the reset handle even after further wrapping.
	var called bool
	wrapped := withDeadlineReset(ctx, func() { called = true; reset() })
	wrapped = context.WithValue(wrapped, k{}, "shadow") // simulate later wrapping
	resetInstallDeadline(wrapped)
	assert.True(t, called, "resetInstallDeadline must invoke the carried reset func")
}
