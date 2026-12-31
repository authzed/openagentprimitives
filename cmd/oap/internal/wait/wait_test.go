package wait_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/util/flowcontrol"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/wait"
)

func TestUntilSucceedsImmediately(t *testing.T) {
	ctx := context.Background()
	called := 0
	err := wait.Until(ctx, 50*time.Millisecond, time.Second, func(context.Context) (bool, error) {
		called++
		return true, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, called)
}

func TestUntilEventuallySucceeds(t *testing.T) {
	ctx := context.Background()
	called := 0
	err := wait.Until(ctx, 5*time.Millisecond, time.Second, func(context.Context) (bool, error) {
		called++
		return called >= 3, nil
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, called, 3)
}

func TestUntilTimeoutReturnsErrTimeout(t *testing.T) {
	ctx := context.Background()
	err := wait.Until(ctx, 5*time.Millisecond, 30*time.Millisecond, func(context.Context) (bool, error) {
		return false, nil
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, wait.ErrTimeout)
}

func TestUntilPropagatesParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	err := wait.Until(ctx, 5*time.Millisecond, time.Hour, func(context.Context) (bool, error) {
		return false, nil
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestUntilPropagatesProbeError(t *testing.T) {
	ctx := context.Background()
	probeErr := errors.New("boom")
	err := wait.Until(ctx, 5*time.Millisecond, time.Second, func(context.Context) (bool, error) {
		return false, probeErr
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, probeErr)
}

// TestUntilReportsTheTimeoutWhenItCutsACallShort. The last call is usually in
// flight, or about to be, when the deadline lands, so what it returns then must
// not stand in for the timeout.
func TestUntilReportsTheTimeoutWhenItCutsACallShort(t *testing.T) {
	// One token an hour: the second Wait cannot be served inside any deadline
	// here, and a limiter told of the deadline says so in an untyped error
	// before it passes.
	limiter := flowcontrol.NewTokenBucketRateLimiter(1.0/3600, 1)
	require.True(t, limiter.TryAccept())

	cases := []struct {
		name string
		fn   func(context.Context) (bool, error)
	}{
		{
			name: "client-go's limiter has no token before the deadline: ErrTimeout",
			fn:   func(ctx context.Context) (bool, error) { return false, limiter.Wait(ctx) },
		},
		{
			name: "a call in flight at the deadline: ErrTimeout",
			fn: func(ctx context.Context) (bool, error) {
				<-ctx.Done()
				return false, ctx.Err()
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := wait.Until(context.Background(), time.Millisecond, 30*time.Millisecond, tc.fn)
			assert.ErrorIs(t, err, wait.ErrTimeout)
		})
	}
}

// TestUntilKeepsACallsOwnTimeout: a context error from a call that timed out by
// itself, while the wait still had time, is that call's failure.
func TestUntilKeepsACallsOwnTimeout(t *testing.T) {
	err := wait.Until(context.Background(), time.Millisecond, time.Hour, func(context.Context) (bool, error) {
		return false, context.DeadlineExceeded
	})
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotErrorIs(t, err, wait.ErrTimeout)
}
