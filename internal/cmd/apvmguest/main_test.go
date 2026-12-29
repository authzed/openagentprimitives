package main

import (
	"context"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGuestRequiresExplicitCeilings(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	require.Error(t, run(context.Background(), []string{"-root", "/tmp"}, a))
}
func TestGuestHealthOnInheritedTransport(t *testing.T) {
	root, e := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, e)
	a, b := net.Pipe()
	defer b.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-root", root, "-max-frame", "4096", "-max-input-bytes", "1024", "-max-output-bytes", "1024", "-max-file-bytes", "1024", "-max-files", "1"}, a)
	}()
	_, e = b.Write([]byte{1, 13, 0, 0, 0, 0})
	require.NoError(t, e)
	var h [6]byte
	_, e = io.ReadFull(b, h[:])
	require.NoError(t, e)
	require.Equal(t, [6]byte{1, 12, 0, 0, 0, 0}, h)
	cancel()
	select {
	case e := <-done:
		require.Error(t, e)
	case <-time.After(time.Second):
		t.Fatal("guest did not cancel")
	}
}

// These start with real blocking inherited socket descriptors, unlike net.Pipe.
func inheritedPair(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	fds, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	require.NoError(t, e)
	require.NoError(t, unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_SNDBUF, 1024))
	f, e := inheritedTransport(fds[0])
	require.NoError(t, e)
	peer := os.NewFile(uintptr(fds[1]), "fixture-peer")
	t.Cleanup(func() { _ = f.Close(); _ = peer.Close() })
	return f, peer
}
func TestInheritedTransportCancellationInterruptsRead(t *testing.T) {
	f, _ := inheritedPair(t)
	root, e := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-root", root, "-max-frame", "4096", "-max-input-bytes", "1024", "-max-output-bytes", "1024", "-max-file-bytes", "1024", "-max-files", "1"}, f)
	}()
	cancel()
	select {
	case e := <-done:
		require.Error(t, e)
	case <-time.After(time.Second):
		t.Fatal("inherited read ignored cancellation")
	}
}
func TestInheritedTransportCloseInterruptsBlockedWrite(t *testing.T) {
	f, peer := inheritedPair(t)
	done := make(chan error, 1)
	go func() { _, e := f.Write(make([]byte, 2<<20)); done <- e }()
	// Read readiness proves the writer started; a 2 MiB write cannot fit the
	// deliberately small socket buffer while the peer reads nothing.
	poll := []unix.PollFd{{Fd: int32(peer.Fd()), Events: unix.POLLIN}}
	n, e := unix.Poll(poll, 1000)
	require.NoError(t, e)
	require.Equal(t, 1, n)
	select {
	case <-done:
		t.Fatal("oversized write unexpectedly completed without reader")
	default:
	}
	require.NoError(t, f.Close())
	select {
	case e := <-done:
		require.Error(t, e)
	case <-time.After(time.Second):
		t.Fatal("close did not interrupt inherited write")
	}
}
func TestInheritedTransportRejectsRegularFile(t *testing.T) {
	f, e := os.CreateTemp(t.TempDir(), "not-socket")
	require.NoError(t, e)
	defer f.Close()
	_, e = inheritedTransport(int(f.Fd()))
	require.Error(t, e)
}
