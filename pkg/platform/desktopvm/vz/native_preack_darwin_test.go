//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
)

// The caller owns the original Start context and polling cadence. No deadline
// is created here, and observing a gate never consumes a still-pending result.
func nativePreACKAwait(ctx context.Context, result <-chan error, ticks <-chan time.Time, observe func() (bool, error)) error {
	for {
		if err := nativePreACKPending(ctx, result); err != nil {
			return err
		}
		ready, err := observe()
		if err != nil {
			return errors.Join(err, nativePreACKPending(ctx, result))
		}
		if ready {
			return nativePreACKPending(ctx, result)
		}
		select {
		case startErr, ok := <-result:
			return nativePreACKCompleted(startErr, ok)
		case <-ctx.Done():
			return nativePreACKPending(ctx, result)
		case _, ok := <-ticks:
			if !ok {
				return fmt.Errorf("pre-ACK observation clock closed")
			}
		}
	}
}

func nativePreACKCompleted(err error, ok bool) error {
	if !ok {
		return fmt.Errorf("Start result channel closed without an outcome")
	}
	if err == nil {
		return fmt.Errorf("Start succeeded before pre-ACK fault; interception missed")
	}
	return fmt.Errorf("Start failed before pre-ACK fault: %w", err)
}

func nativePreACKPending(ctx context.Context, result <-chan error) error {
	select {
	case err, ok := <-result:
		return nativePreACKCompleted(err, ok)
	default:
		return ctx.Err()
	}
}

func nativePreACKGate(record domainRecord, intent *nativeStartIntent) (bool, error) {
	if record.Fencing || record.Fenced {
		return false, fmt.Errorf("ownership termination already started; pre-ACK fault cannot qualify")
	}
	if record.Physical != nil {
		return false, fmt.Errorf("physical ACK already committed; pre-ACK interception missed")
	}
	if !record.BootDispatched {
		return false, nil
	}
	if record.Helper == nil || record.Supervisor == nil {
		return false, fmt.Errorf("boot dispatch is missing exact helper/supervisor identity")
	}
	if intent == nil {
		return false, nil
	}
	if intent.Ownership != record.Ownership || intent.Helper != *record.Helper {
		return false, fmt.Errorf("native intent ownership/helper identity mismatch")
	}
	return true, nil
}

func nativePreACKIntentPending(err error) bool {
	// native-start.json is created exclusively then written/synced in place;
	// absent or incomplete bytes can be observed before that write completes.
	return os.IsNotExist(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

type nativePreACKProgress struct {
	Record                           domainRecord
	Intent                           *nativeStartIntent
	DomainReadError, IntentReadError string
}

type nativePreACKClock struct {
	now, deadline time.Time
	done          chan struct{}
	expired       bool
}

func newNativePreACKClock() *nativePreACKClock {
	now := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	return &nativePreACKClock{now: now, deadline: now.Add(45 * time.Second), done: make(chan struct{})}
}
func (c *nativePreACKClock) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *nativePreACKClock) Done() <-chan struct{}       { return c.done }
func (c *nativePreACKClock) Err() error {
	if c.expired {
		return context.DeadlineExceeded
	}
	return nil
}
func (c *nativePreACKClock) Value(any) any { return nil }
func (c *nativePreACKClock) advance(now time.Time) {
	c.now = now
	if !now.Before(c.deadline) && !c.expired {
		c.expired = true
		close(c.done)
	}
}

func nativePreACKTestGate() (domainRecord, *nativeStartIntent) {
	owner := desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: "/synthetic/domain"}
	helper := processID{PID: 100002, Version: 2, Unique: 12, Boot: "test-boot"}
	record := domainRecord{Version: 1, Ownership: owner, Supervisor: &processID{PID: 100001, Version: 1, Unique: 11, Boot: "test-boot"}, Helper: &helper, BootDispatched: true}
	return record, &nativeStartIntent{Ownership: owner, Helper: helper}
}

func TestNativePreACKPendingPreparationUsesOriginalStartContext(t *testing.T) {
	clock := newNativePreACKClock()
	created := clock.now
	originalDeadline, _ := clock.Deadline()
	ticks := make(chan time.Time, 2)
	ticks <- created.Add(9 * time.Second)
	ticks <- created.Add(22 * time.Second)
	calls := 0
	at := []time.Duration{0, 9 * time.Second, 22 * time.Second}
	err := nativePreACKAwait(clock, make(chan error, 1), ticks, func() (bool, error) {
		clock.advance(created.Add(at[calls]))
		calls++
		return clock.now.Equal(created.Add(22 * time.Second)), nil
	})
	require.NoError(t, err)
	require.Equal(t, 3, calls)
	require.Equal(t, created.Add(22*time.Second), clock.now)
	deadline, _ := clock.Deadline()
	require.Equal(t, originalDeadline, deadline)
}

func TestNativePreACKEarlyStartCompletionRejectsInterception(t *testing.T) {
	for _, startErr := range []error{errors.New("prepare failed"), nil} {
		clock := newNativePreACKClock()
		result := make(chan error, 1)
		result <- startErr
		calls := 0
		err := nativePreACKAwait(clock, result, make(chan time.Time), func() (bool, error) { calls++; return true, nil })
		require.Error(t, err)
		require.Zero(t, calls)
		if startErr != nil {
			require.ErrorIs(t, err, startErr)
		} else {
			require.ErrorContains(t, err, "succeeded")
		}
		result <- startErr
		require.Error(t, nativePreACKPending(clock, result))
	}
}

func TestNativePreACKStartCompletionCannotRaceReadyGate(t *testing.T) {
	result := make(chan error, 1)
	err := nativePreACKAwait(newNativePreACKClock(), result, make(chan time.Time), func() (bool, error) { result <- nil; return true, nil })
	require.ErrorContains(t, err, "succeeded")
}

func TestNativePreACKReadErrorsAreNotTimeoutMasked(t *testing.T) {
	original := errors.New("native intent ownership mismatch")
	ticks := make(chan time.Time)
	close(ticks)
	err := nativePreACKAwait(newNativePreACKClock(), make(chan error, 1), ticks, func() (bool, error) { return false, original })
	require.ErrorIs(t, err, original)
}

func TestNativePreACKOriginalDeadlineStopsObservation(t *testing.T) {
	clock := newNativePreACKClock()
	original := clock.deadline
	ticks := make(chan time.Time, 1)
	ticks <- original
	calls := 0
	err := nativePreACKAwait(clock, make(chan error, 1), ticks, func() (bool, error) { calls++; clock.advance(original); return false, nil })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 1, calls)
	require.Equal(t, original, clock.deadline)
	require.ErrorIs(t, nativePreACKAwait(clock, make(chan error, 1), ticks, func() (bool, error) { t.Error("expired context must not observe or qualify gate"); return true, nil }), context.DeadlineExceeded)
}

func TestNativePreACKGateRequiresExactUnacknowledgedIntent(t *testing.T) {
	for _, kind := range []string{"valid", "not dispatched", "missing intent", "physical ACK won", "missing helper", "missing supervisor", "different helper", "different ownership", "fencing underway", "already fenced", "both fencing flags"} {
		t.Run(kind, func(t *testing.T) {
			record, intent := nativePreACKTestGate()
			switch kind {
			case "not dispatched":
				record.BootDispatched = false
				intent = nil
			case "missing intent":
				intent = nil
			case "physical ACK won":
				record.Physical = &processID{PID: 100003}
			case "missing helper":
				record.Helper = nil
			case "missing supervisor":
				record.Supervisor = nil
			case "different helper":
				intent.Helper.Version++
			case "different ownership":
				intent.Ownership.Token = "different"
			case "fencing underway":
				record.Fencing = true
			case "already fenced":
				record.Fenced = true
			case "both fencing flags":
				record.Fencing, record.Fenced = true, true
			}
			ready, err := nativePreACKGate(record, intent)
			if kind == "valid" {
				require.NoError(t, err)
				require.True(t, ready)
			} else if kind == "not dispatched" || kind == "missing intent" {
				require.NoError(t, err)
				require.False(t, ready)
			} else {
				require.Error(t, err)
				require.False(t, ready)
			}
		})
	}
}

func TestNativePreACKIntentReadClassifiesOnlyInFlightWrites(t *testing.T) {
	for _, err := range []error{os.ErrNotExist, io.EOF, io.ErrUnexpectedEOF} {
		require.True(t, nativePreACKIntentPending(err))
	}
	for _, err := range []error{os.ErrPermission, errors.New("native start ownership mismatch"), errors.New("invalid native start intent")} {
		require.False(t, nativePreACKIntentPending(err))
	}
}

func TestNativePreACKReadFailureRetainsConcurrentStartError(t *testing.T) {
	result := make(chan error, 1)
	startErr := errors.New("early Prepare error")
	readErr := errors.New("latest ledger read error")
	err := nativePreACKAwait(newNativePreACKClock(), result, make(chan time.Time), func() (bool, error) { result <- startErr; return false, readErr })
	require.ErrorIs(t, err, readErr)
	require.ErrorIs(t, err, startErr)
}

func TestNativePreACKGateUnderTerminationCannotQualifyFault(t *testing.T) {
	for _, fenced := range []bool{false, true} {
		record, intent := nativePreACKTestGate()
		record.Fencing = !fenced
		record.Fenced = fenced
		result := make(chan error, 1) // Start is still pending while termination runs.
		err := nativePreACKAwait(newNativePreACKClock(), result, make(chan time.Time), func() (bool, error) { return nativePreACKGate(record, intent) })
		require.Error(t, err, "pending Start cannot qualify a fault after ownership fencing")
	}
}
