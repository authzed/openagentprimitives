package vmguest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/stretchr/testify/require"
)

// A completed stdin EOF must not overwrite the concurrent reply-header wait.
func TestProtocolDiagnosticsIndependentDirections(t *testing.T) {
	a, b := net.Pipe()
	c, err := NewClient(a, "diagnostic", testLimits(t.TempDir()), testGates())
	require.NoError(t, err)
	defer a.Close()
	defer b.Close()
	received := make(chan struct{})
	peer := make(chan error, 1)
	go func() {
		for _, want := range []operation{opExec, opStdinEOF} {
			op, n, e := readHeader(b, 4096)
			if e != nil {
				peer <- e
				return
			}
			if op != want {
				peer <- ErrProtocol
				return
			}
			if _, e = readPayload(b, n); e != nil {
				peer <- e
				return
			}
		}
		close(received)
		var buf [1]byte
		_, e := b.Read(buf[:])
		peer <- e
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, e := c.Exec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", "private-command"}})
		done <- e
	}()
	<-received
	require.Eventually(t, func() bool {
		s := c.ProtocolSnapshot()
		return s.Receive.Phase == PhaseHeader && s.Transmit.Frames == 2
	}, time.Second, time.Millisecond)
	s := c.ProtocolSnapshot()
	require.Equal(t, ProtocolExec, s.Operation)
	require.Equal(t, PhaseComplete, s.Transmit.Phase)
	require.Equal(t, uint8(opStdinEOF), s.Transmit.Kind)
	require.False(t, s.ExitReceived)
	cancel()
	require.Error(t, <-done)
	<-peer
	s = c.ProtocolSnapshot()
	require.Equal(t, FailureCancelled, s.Context)
	encoded, err := json.Marshal(s)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private-command")
}

// Snapshot must expose a partial body read without waiting for the read lock.
func TestProtocolDiagnosticsPartialPayloadAndTerminalError(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c, err := NewClient(a, "diagnostic", testLimits(t.TempDir()), testGates())
	require.NoError(t, err)
	start := make(chan struct{})
	release := make(chan struct{})
	peer := make(chan error, 1)
	go func() {
		op, n, e := readHeader(b, 4096)
		if e != nil {
			peer <- e
			return
		}
		_, e = readPayload(b, n)
		if e != nil || op != opExec {
			peer <- ErrProtocol
			return
		}
		// stdout header declares four bytes; only two arrive before the barrier.
		_, e = b.Write([]byte{1, 4, 0, 0, 0, 4, 's', 'e'})
		if e != nil {
			peer <- e
			return
		}
		close(start)
		<-release
		peer <- b.Close()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := c.StreamExec(ctx, toolsexec.Request{Command: []string{"unused"}})
	require.NoError(t, err)
	defer stream.Close()
	<-start
	require.Eventually(t, func() bool { return c.ProtocolSnapshot().Receive.Bytes == 8 }, time.Second, time.Millisecond)
	s := c.ProtocolSnapshot()
	require.Equal(t, PhasePayload, s.Receive.Phase)
	require.Equal(t, uint8(opStdout), s.Receive.Kind)
	require.Equal(t, uint64(8), s.Receive.Bytes)
	close(release)
	_, err = stream.Wait()
	require.Error(t, err)
	require.NoError(t, <-peer)
	require.Equal(t, FailureEOF, c.ProtocolSnapshot().Terminal)
}

func TestProtocolDiagnosticsBlockedGateAndOutputDrain(t *testing.T) {
	for _, gate := range []bool{true, false} {
		t.Run(map[bool]string{true: "output gate", false: "stdout drain"}[gate], func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			entered := make(chan struct{})
			release := make(chan struct{})
			g := testGates()
			if gate {
				g.ReserveOutput = func(context.Context, int64) error { close(entered); <-release; return errors.New("secret-raw-error") }
			}
			c, err := NewClient(a, "diagnostic", testLimits(t.TempDir()), g)
			require.NoError(t, err)
			peer := make(chan error, 1)
			go func() {
				op, n, e := readHeader(b, 4096)
				if e != nil {
					peer <- e
					return
				}
				_, e = readPayload(b, n)
				if e != nil || op != opExec {
					peer <- ErrProtocol
					return
				}
				peer <- writeFrame(b, opStdout, []byte("secret-output"), 4096)
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s, err := c.StreamExec(ctx, toolsexec.Request{Command: []string{"unused"}})
			require.NoError(t, err)
			defer s.Close()
			if gate {
				<-entered
				d := c.ProtocolSnapshot()
				require.True(t, d.GateActive)
				require.Equal(t, GateOutput, d.Gate)
				close(release)
			} else {
				require.Eventually(t, func() bool { return c.ProtocolSnapshot().OutputActive }, time.Second, time.Millisecond)
				d := c.ProtocolSnapshot()
				require.Equal(t, uint8(opStdout), d.OutputKind)
				_, err = io.CopyN(io.Discard, s.Stdout, 13)
				require.NoError(t, err)
				require.NoError(t, <-peer)
				cancel()
			}
			_, err = s.Wait()
			require.Error(t, err)
			if gate {
				require.Error(t, <-peer)
				require.Equal(t, FailureOther, c.ProtocolSnapshot().Terminal)
			}
			encoded, e := json.Marshal(c.ProtocolSnapshot())
			require.NoError(t, e)
			require.False(t, bytes.Contains(encoded, []byte("secret")))
		})
	}
}

// Health cancellation must publish its terminal classification before returning.
func TestProtocolDiagnosticsHealthCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancelled", true: "deadline"}[deadline], func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			c, err := NewClient(a, "diagnostic", testLimits(t.TempDir()), testGates())
			require.NoError(t, err)
			received := make(chan struct{})
			peer := make(chan error, 1)
			go func() {
				op, n, e := readHeader(b, 4096)
				if e != nil || op != opHealth || n != 0 {
					peer <- ErrProtocol
					return
				}
				close(received)
				var data [1]byte
				_, e = b.Read(data[:])
				peer <- e
			}()
			var ctx context.Context
			var cancel context.CancelFunc
			if deadline {
				ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.Health(ctx) }()
			select {
			case <-received:
			case <-time.After(time.Second):
				t.Fatal("Health request not received")
			}
			require.Eventually(t, func() bool { return c.ProtocolSnapshot().Receive.Phase == PhaseHeader }, time.Second, time.Millisecond)
			require.Equal(t, ProtocolHealth, c.ProtocolSnapshot().Operation)
			if !deadline {
				cancel()
			}
			require.Error(t, <-done)
			require.Error(t, <-peer)
			want := FailureCancelled
			if deadline {
				want = FailureDeadline
			}
			require.Equal(t, want, c.ProtocolSnapshot().Terminal)
			require.Equal(t, want, c.ProtocolSnapshot().Context)
		})
	}
}
func TestProtocolDiagnosticsCompletedHealthCancellationIsHarmless(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c, err := NewClient(a, "diagnostic", testLimits(t.TempDir()), testGates())
	require.NoError(t, err)
	peer := make(chan error, 1)
	go func() {
		for range 2 {
			op, n, e := readHeader(b, 4096)
			if e != nil || op != opHealth || n != 0 {
				peer <- ErrProtocol
				return
			}
			if e = writeFrame(b, opOK, nil, 4096); e != nil {
				peer <- e
				return
			}
		}
		peer <- nil
	}()
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, c.Health(ctx))
	cancel()
	require.NoError(t, c.Health(context.Background()))
	require.NoError(t, <-peer)
	require.Equal(t, FailureNone, c.ProtocolSnapshot().Terminal)
	require.Equal(t, FailureNone, c.ProtocolSnapshot().Context)
}
