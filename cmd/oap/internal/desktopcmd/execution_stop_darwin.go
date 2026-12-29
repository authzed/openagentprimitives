//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"errors"
)

// Only stopExecution may construct this type, after complete host cleanup.
// A joined error containing it is not itself a relay-only failure.
type executionRelayStopError struct{ error }

func (e *executionRelayStopError) Unwrap() error { return e.error }

func stopExecutionAndVM(ctx context.Context, stop, down func(context.Context) error) (bool, error) {
	stopErr := stop(ctx)
	if stopErr != nil {
		if _, onlyRelay := stopErr.(*executionRelayStopError); !onlyRelay {
			return false, stopErr
		}
	}
	downErr := down(ctx)
	return downErr == nil, errors.Join(stopErr, downErr)
}

// Headless shutdown must still attempt VM teardown after host cleanup failure:
// there is no running UI left to own the VM or offer a retry.
func stopHeadlessExecutionAndVM(ctx context.Context, stop, down func(context.Context) error, logf func(string, ...any)) error {
	stopErr := stop(ctx)
	downErr := down(ctx)
	if _, onlyRelay := stopErr.(*executionRelayStopError); onlyRelay && downErr == nil {
		// Host cleanup completed and the stopped VM's relay no longer exists.
		logf("stopped VM; relay SSH stop acknowledgement unavailable: %v", stopErr)
		return nil
	}
	return errors.Join(stopErr, downErr)
}
