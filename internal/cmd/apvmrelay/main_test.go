package main

import (
	"context"
	"github.com/stretchr/testify/require"
	"io"
	"net"
	"runtime"
	"testing"
)

func TestRelayPreservesOpaqueBytesAndClosesPeer(t *testing.T) {
	a, client := net.Pipe()
	b, host := net.Pipe()
	defer client.Close()
	defer host.Close()
	done := make(chan error, 1)
	go func() { done <- forward(context.Background(), a, b) }()
	data := []byte{0x16, 0x03, 0x03, 0, 3, 0xff, 0, 0x7f}
	sent := make(chan error, 1)
	go func() { _, err := client.Write(data); sent <- err }()
	got := make([]byte, len(data))
	_, err := io.ReadFull(host, got)
	require.NoError(t, err)
	require.Equal(t, data, got)
	require.NoError(t, <-sent)
	require.NoError(t, client.Close())
	require.NoError(t, <-done)
	_, err = host.Write([]byte("closed"))
	require.Error(t, err)
}

func TestRelayCannotOpenHostListenerOnUnsupportedPlatform(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux is the trusted relay platform")
	}
	_, err := relayListenAddress()
	require.Error(t, err)
}
