//go:build linux

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func ptyPair(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	require.NoError(t, unix.IoctlSetPointerInt(master, unix.TIOCSPTLCK, 0))
	n, err := unix.IoctlGetInt(master, unix.TIOCGPTN)
	require.NoError(t, err)
	slave, err := unix.Open(fmt.Sprintf("/dev/pts/%d", n), unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	guest, err := serialTransport(slave)
	require.NoError(t, err)
	peer := os.NewFile(uintptr(master), "fixture-serial-peer")
	require.NotNil(t, peer)
	t.Cleanup(func() { _ = guest.Close(); _ = peer.Close() })
	return guest, peer
}

func TestSerialTransportCarriesBinaryGuestProtocolAndCancels(t *testing.T) {
	guest, peer := ptyPair(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-root", root, "-max-frame", "4096", "-max-input-bytes", "1024", "-max-output-bytes", "1024", "-max-file-bytes", "1024", "-max-files", "1", "-serial-device", "/dev/ttyS0"}, guest)
	}()
	_, err = peer.Write([]byte{1, 13, 0, 0, 0, 0})
	require.NoError(t, err)
	response := make(chan [6]byte, 1)
	readErr := make(chan error, 1)
	go func() {
		var header [6]byte
		_, e := io.ReadFull(peer, header[:])
		response <- header
		readErr <- e
	}()
	select {
	case header := <-response:
		require.NoError(t, <-readErr)
		require.Equal(t, [6]byte{1, 12, 0, 0, 0, 0}, header)
	case <-time.After(2 * time.Second):
		t.Fatal("serial guest health response timed out")
	}
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("serial guest ignored cancellation")
	}
}

func TestSerialTransportRejectsRegularFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "not-serial")
	require.NoError(t, err)
	defer f.Close()
	dup, err := unix.Dup(int(f.Fd()))
	require.NoError(t, err)
	_, err = serialTransport(dup)
	require.ErrorContains(t, err, "character device")
}

func TestSerialOptionRejectsArbitraryDevice(t *testing.T) {
	_, _, err := parseConfig([]string{"-serial-device", "/dev/pts/1"})
	require.ErrorContains(t, err, "unsupported")
}
