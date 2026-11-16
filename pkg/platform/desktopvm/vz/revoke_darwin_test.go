//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"github.com/stretchr/testify/require"
	"net"
	"net/rpc"
	"testing"
	"time"
)

func TestProxyRevokeBoundsBlockedRequestWrite(t *testing.T) {
	conn, peer := net.Pipe()
	client := rpc.NewClient(conn)
	p := &proxy{client: client}
	done := make(chan struct{})
	go func() { p.Revoke(0); close(done) }()
	defer func() { closeLogged(peer); closeLogged(client); <-done }()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("Revoke timeout did not interrupt blocked RPC request write")
	}
	require.True(t, p.Snapshot().ObservationFailed)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.Error(t, p.Await(ctx), "transport failure must not manufacture cleanup success")
}

// A completed revoke must disarm its timeout callback: later cancellation must
// not close a still-owned transport or affect a subsequently bound client.
type revokeService struct{}

func (*revokeService) Revoke(uint64, *Empty) error { return nil }
func TestProxyRevokeDisarmsWatchdogAfterSuccess(t *testing.T) {
	conn, peer := net.Pipe()
	client := rpc.NewClient(conn)
	defer closeLogged(client)
	defer closeLogged(peer)
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("Supervisor", &revokeService{}))
	served := make(chan struct{})
	go func() { server.ServeConn(peer); close(served) }()
	defer func() { closeLogged(client); <-served }()
	ctx, cancel := context.WithCancel(context.Background())
	p := &proxy{client: client}
	p.revoke(ctx, 0)
	cancel()
	require.NoError(t, client.Call("Supervisor.Revoke", uint64(0), &Empty{}))
}
