// Package wait provides a generic "poll until condition" helper used by
// oap init and oap agent run.
package wait

import (
	"context"
	"errors"
	"time"
)

// ErrTimeout is returned by Until when the deadline elapses before fn
// returns (true, nil).
var ErrTimeout = errors.New("wait: timeout")

// Until polls fn at every interval until fn returns (true, nil), the deadline
// elapses (returns ErrTimeout), ctx ends (returns ctx.Err()), or fn returns an
// error of its own (returned as it is).
//
// The context fn receives is CANCELLED at the deadline and does not announce it
// in advance. client-go's rate limiter reads an announced deadline and refuses a
// request it would have to hold past it, with an untyped error that can arrive
// before the deadline does: fn would return that as a failed read, and the
// caller would lose the timeout it has an answer for. With only a cancellation
// to go on, the limiter waits, and what it returns then is a context error. A
// deadline ctx itself carries is still visible to fn.
func Until(ctx context.Context, interval, deadline time.Duration, fn func(context.Context) (bool, error)) error {
	pollCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer time.AfterFunc(deadline, cancel).Stop()

	// ended says which of the two ended pollCtx.
	ended := func() error {
		if err := ctx.Err(); err != nil {
			// Parent cancelled (e.g., Ctrl-C): propagate the parent's error.
			return err
		}
		return ErrTimeout
	}

	for {
		ok, err := fn(pollCtx)
		if err != nil {
			// A call cut short by the end of the wait is the wait ending, not a
			// failure of the call. Both halves matter: a context error while
			// pollCtx is live is a timeout of fn's own, and any other error is
			// a real one however late it arrives.
			if pollCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return ended()
			}
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-pollCtx.Done():
			return ended()
		case <-time.After(interval):
		}
	}
}
