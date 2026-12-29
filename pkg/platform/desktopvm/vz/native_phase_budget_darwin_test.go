//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeWedgedPhaseBudget(t *testing.T) {
	created := time.Now()
	absolute := created.Add(90 * time.Second)
	start, guest, cancel := nativeWedgedContexts(context.Background(), absolute)
	defer cancel()
	startDeadline, ok := start.Deadline()
	require.True(t, ok)
	require.WithinDuration(t, created.Add(45*time.Second), startDeadline, time.Second)
	guestDeadline, ok := guest.Deadline()
	require.True(t, ok)
	require.Equal(t, absolute, guestDeadline)
	// Simulate delayed Start completion by consuming the original lifetime.
	delayedAbsolute := created.Add(60 * time.Second)
	_, delayedGuest, delayedCancel := nativeWedgedContexts(context.Background(), delayedAbsolute)
	defer delayedCancel()
	deadline, _ := delayedGuest.Deadline()
	require.Equal(t, delayedAbsolute, deadline)
	require.Less(t, time.Until(deadline), 60*time.Second)
}

func TestNativeWedgedPhaseRejectsExpiryAndErrorsBeforeLaterActions(t *testing.T) {
	failure := errors.New("phase failed")
	for _, tc := range []struct {
		name     string
		expired  bool
		phaseErr error
	}{
		{name: "expired before guest", expired: true},
		{name: "guest failure", phaseErr: failure},
		{name: "health failure", phaseErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expiry := time.Now().Add(time.Minute)
			if tc.expired {
				expiry = time.Now().Add(-time.Second)
			}
			_, ctx, cancel := nativeWedgedContexts(context.Background(), expiry)
			defer cancel()
			calls := 0
			err := nativeWedgedPhase(ctx, func() error { calls++; return tc.phaseErr })
			if err == nil {
				calls++
				t.Fatal("failure allowed dispatch/fault")
			}
			if tc.expired {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Zero(t, calls)
			} else {
				require.ErrorIs(t, err, tc.phaseErr)
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestNativeWedgedPhaseCancellationDuringOperationFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	require.ErrorIs(t, nativeWedgedPhase(ctx, func() error { cancel(); return nil }), context.Canceled)
}

func TestNativeWedgedProtocolProgressWithoutPayloads(t *testing.T) {
	read, write := io.Pipe()
	defer read.Close()
	defer write.Close()
	conn := &nativeWedgedIO{ReadWriteCloser: nativeWedgedTestDuplex{Reader: read, Writer: io.Discard, Closer: read}}
	result := make(chan error, 1)
	go func() { buf := make([]byte, 3); _, err := io.ReadFull(conn, buf); result <- err }()
	// Read blocks until bytes arrive, so completion must remain unreported.
	require.Eventually(t, func() bool { r, _ := conn.progress(); return r.Begun == 1 }, time.Second, time.Millisecond)
	r, w := conn.progress()
	require.Zero(t, r.Completed)
	require.Zero(t, w.Begun)
	_, err := conn.Write([]byte("secret-protocol-content"))
	require.NoError(t, err)
	_, err = write.Write([]byte("abc"))
	require.NoError(t, err)
	require.NoError(t, <-result)
	r, w = conn.progress()
	require.Equal(t, nativeWedgedProgress{Begun: 1, Completed: 1, Bytes: 3}, r)
	require.Equal(t, nativeWedgedProgress{Begun: 1, Completed: 1, Bytes: 23}, w)
	require.Equal(t, "transport error (text omitted)", nativeWedgedIOError(errors.New("secret-protocol-content")))
	require.Equal(t, "EOF", nativeWedgedIOError(io.EOF))
}

type nativeWedgedTestDuplex struct {
	io.Reader
	io.Writer
	io.Closer
}

func TestNativeWedgedErrorDiagnosticIsBounded(t *testing.T) {
	require.Empty(t, nativeWedgedError(nil))
	require.Equal(t, "context deadline exceeded", nativeWedgedError(context.DeadlineExceeded))
	require.LessOrEqual(t, len(nativeWedgedError(errors.New(strings.Repeat("x", 4096)))), 512)
}

func TestNativeWedgedEarlierParentCannotExtendAbsoluteCap(t *testing.T) {
	original := time.Now().Add(20 * time.Second)
	parent, cancel := context.WithDeadline(context.Background(), original)
	defer cancel()
	start, guest, stop := nativeWedgedContexts(parent, time.Now().Add(90*time.Second))
	defer stop()
	for _, ctx := range []context.Context{start, guest} {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.Equal(t, original, deadline)
	}
	cancel()
	require.ErrorIs(t, nativeWedgedPhase(guest, func() error { t.Fatal("canceled authority dispatched"); return nil }), context.Canceled)
}
