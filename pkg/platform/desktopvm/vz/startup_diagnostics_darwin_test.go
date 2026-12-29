//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/rpc"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func startupTestLine(stage startupStage, n int64) string {
	return fmt.Sprintf("%s%d %d\n", startupPrefix, stage, n)
}
func TestStartupCaptureFragmentOrderAndBounds(t *testing.T) {
	var c startupCapture
	input := startupTestLine(startupReadLaunch, 1700000000000000001) + startupTestLine(startupPower, 1700000000000000002)
	for _, b := range []byte(input) {
		n, e := c.Write([]byte{b})
		require.NoError(t, e)
		require.Equal(t, 1, n)
	}
	s := c.snapshot()
	require.Equal(t, 2, s.Count)
	require.Equal(t, startupReadLaunch, s.Records[0].Stage)
	require.Equal(t, startupPower, s.Records[1].Stage)
	require.Equal(t, int64(1700000000000000002), s.Records[1].UnixNano)
	for range 30 {
		_, _ = c.Write([]byte(startupTestLine(startupRPCServe, 1700000000000000003)))
	}
	require.Equal(t, 16, c.snapshot().Count)
	require.True(t, c.snapshot().Dropped)
	_, _ = c.Write([]byte(strings.Repeat("private secret bytes\n", 10000)))
	require.Equal(t, startupByteLimit, c.snapshot().Processed)
}
func TestStartupCaptureRejectsRawMalformedAndOverflow(t *testing.T) {
	for _, bad := range []string{"token=secret\n", "APVMSTART 2 1 1700000000000000000\n", startupPrefix + "99 1700000000000000000\n", startupPrefix + "01 1700000000000000000\n", startupPrefix + "1 9223372036854775808\n", startupPrefix + "1 -3\n", startupPrefix + "1 1 secret\n", startupPrefix + strings.Repeat("9", 1000) + "\n"} {
		var c startupCapture
		_, _ = c.Write([]byte(bad))
		_, _ = c.Write([]byte(startupTestLine(startupBirth, 1700000000000000000)))
		s := c.snapshot()
		require.Equal(t, 1, s.Count, bad)
		require.Equal(t, startupBirth, s.Records[0].Stage)
	}
}
func TestSupervisorPingFailureSafeSnapshot(t *testing.T) {
	for _, exited := range []bool{false, true} {
		t.Run(fmt.Sprint(exited), func(t *testing.T) {
			var c startupCapture
			_, _ = c.Write([]byte("token=never-display\n" + startupTestLine(startupPower, 1700000000000000000)))
			done := make(chan struct{})
			exit := 7
			if exited {
				close(done)
			}
			err := pingSupervisor(context.Background(), &c, time.Now(), done, &exit, func(ctx context.Context) error {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.InDelta(t, 5, time.Until(deadline).Seconds(), 0.1)
				return context.DeadlineExceeded
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Contains(t, err.Error(), "phase=power-register")
			require.Contains(t, err.Error(), fmt.Sprintf("exitKnown=%t", exited))
			if exited {
				require.Contains(t, err.Error(), "exitCode=7")
			}
			require.NotContains(t, err.Error(), "never-display")
			require.LessOrEqual(t, len(err.Error()), 1024)
			require.Contains(t, err.Error()[:min(len(err.Error()), 512)], "pingElapsedNs=")
		})
	}
}
func TestStartupDiagnosticsCannotAuthorize(t *testing.T) {
	var c startupCapture
	_, _ = c.Write([]byte(strings.Repeat("signature=private\n", 10000)))
	cause := errors.New("token=never-display")
	err := pingSupervisor(context.Background(), &c, time.Now(), nil, nil, func(context.Context) error { return cause })
	require.ErrorIs(t, err, cause)
	require.NotContains(t, err.Error(), "never-display")
	require.NoError(t, pingSupervisor(context.Background(), &c, time.Now(), nil, nil, func(context.Context) error { return nil }))
}

func TestStartupEmitterNonblockingPipe(t *testing.T) {
	read, write, err := os.Pipe()
	require.NoError(t, err)
	defer read.Close()
	defer write.Close()
	emitter := startupEmitterForFD(int(write.Fd()))
	require.True(t, emitter.enabled)
	emitter.mark(startupReadLaunch)
	var buf [128]byte
	n, err := read.Read(buf[:])
	require.NoError(t, err)
	var capture startupCapture
	_, _ = capture.Write(buf[:n])
	require.Equal(t, 1, capture.snapshot().Count)
	require.Equal(t, startupReadLaunch, capture.snapshot().Records[0].Stage)
	require.Positive(t, capture.snapshot().Records[0].UnixNano)
	// Fill the nonblocking pipe, then prove the real emitter drops EAGAIN.
	var flood [4096]byte
	for {
		_, err = unix.Write(emitter.fd, flood[:])
		if err != nil {
			break
		}
	}
	require.ErrorIs(t, err, unix.EAGAIN)
	emitter.mark(startupRPCServe)
	require.NoError(t, write.Close())
	emitter.mark(startupRPCServe) // closed descriptor also cannot affect startup
	require.False(t, startupEmitterForFD(-1).enabled)
	file, err := os.CreateTemp(t.TempDir(), "not-pipe")
	require.NoError(t, err)
	defer file.Close()
	require.False(t, startupEmitterForFD(int(file.Fd())).enabled)
	require.False(t, newStartupEmitter("helper").enabled)
	require.False(t, newStartupEmitter("recovery").enabled)
}

func TestStartupCaptureDropContentionAndAllocationBound(t *testing.T) {
	var c startupCapture
	_, _ = c.Write([]byte(startupPrefix + "1 "))
	c.mu.Lock()
	n, err := c.Write([]byte("secret"))
	require.NoError(t, err)
	require.Equal(t, 6, n)
	require.True(t, c.snapshot().Unavailable)
	c.mu.Unlock()
	_, _ = c.Write([]byte("1700000000000000000\n" + startupTestLine(startupRPCServe, 1700000000000000001)))
	require.Equal(t, 1, c.snapshot().Count) // no joining across dropped input
	require.True(t, c.snapshot().Dropped)
	flood := []byte(strings.Repeat("secret", startupByteLimit))
	var bounded startupCapture
	require.Zero(t, testing.AllocsPerRun(20, func() {
		bounded.state = startupSnapshot{}
		bounded.reset()
		_, _ = bounded.Write(flood)
		_, _ = bounded.Write(flood)
	}))
	require.Equal(t, startupRPCServe, c.snapshot().Records[0].Stage)
}

func TestStartupSnapshotMaximumAndCanceledContext(t *testing.T) {
	var c startupCapture
	for range startupRecordLimit {
		_, _ = c.Write([]byte(startupTestLine(startupRPCServe, math.MaxInt64)))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := pingSupervisor(ctx, &c, time.Now(), nil, nil, func(ctx context.Context) error { return ctx.Err() })
	require.ErrorIs(t, err, context.Canceled)
	require.LessOrEqual(t, len(err.Error()), 1024)
	for _, key := range []string{"phase=rpc-serve", "elapsedNs=", "pingElapsedNs=", "exitKnown=false", "exitCode=0", "cause=canceled"} {
		require.Contains(t, err.Error()[:min(512, len(err.Error()))], key)
	}
}

// Exercise the same Ping transport and error wrapper used by Provider.Open,
// with an in-memory peer that exits before replying. No process is launched.
func TestSupervisorPingTransportExitSnapshot(t *testing.T) {
	a, b := net.Pipe()
	client := rpc.NewClient(a)
	defer client.Close()
	done := make(chan struct{})
	var exit int
	var c startupCapture
	err := pingSupervisor(context.Background(), &c, time.Now(), done, &exit, func(ctx context.Context) error {
		_, _ = c.Write([]byte(startupTestLine(startupReadLaunch, 1700000000000000000)))
		exit = 7
		close(done)
		require.NoError(t, b.Close())
		return rpcCall(ctx, client, "Supervisor.Ping", Empty{}, &Empty{})
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "phase=read-launch")
	require.Contains(t, err.Error(), "exitKnown=true exitCode=7 cause=rpc-failure")
}
