//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/rpc"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

type stopRPCWorker struct {
	configured, configureRelease, killed, waitEntered, waitRelease chan struct{}
	killOnce                                                       sync.Once
	starts                                                         atomic.Int32
}

func (w *stopRPCWorker) Configure(desktopvm.Resources) error {
	close(w.configured)
	<-w.configureRelease
	return nil
}
func (w *stopRPCWorker) Start(context.Context) error { w.starts.Add(1); return nil }
func (w *stopRPCWorker) Stop(context.Context) error  { return w.Kill() }
func (w *stopRPCWorker) Kill() error                 { w.killOnce.Do(func() { close(w.killed) }); return nil }
func (w *stopRPCWorker) Wait() error {
	<-w.killed
	close(w.waitEntered)
	<-w.waitRelease
	return nil
}

type stopRPCConn struct {
	net.Conn
	writes atomic.Int32
}

func (c *stopRPCConn) Write(p []byte) (int, error) { c.writes.Add(1); return c.Conn.Write(p) }

type stopRPCProvider struct {
	worker                         *stopRPCWorker
	clock                          hostClock
	client                         *proxy
	supervisor                     *desktopvm.Supervisor
	conn                           *stopRPCConn
	served                         chan struct{}
	cleanupEntered, cleanupRelease chan struct{}
}

func (p *stopRPCProvider) Open(_ context.Context, spec desktopvm.WorkerSpec) (desktopvm.SupervisorClient, error) {
	s, err := desktopvm.NewSupervisor(spec, p.worker, p.clock)
	if err != nil {
		return nil, err
	}
	p.supervisor = s
	conn, peer := net.Pipe()
	p.conn = &stopRPCConn{Conn: conn}
	p.client = &proxy{client: rpc.NewClient(p.conn)}
	server := rpc.NewServer()
	// Use the real worker-side Start/Revoke/Await implementation. This auxiliary
	// nativeWorker only holds Accept's lease update; no helper or VM is created.
	worker := &nativeWorker{launch: launch{Absolute: p.clock.Now().Monotonic + time.Minute}}
	if err := server.RegisterName("Supervisor", &supervisorRPC{s: s, w: worker, clock: p.clock}); err != nil {
		closeLogged(peer)
		closeLogged(p.client.client)
		return nil, err
	}
	p.served = make(chan struct{})
	go func() { server.ServeConn(peer); close(p.served) }()
	return p.client, nil
}
func (p *stopRPCProvider) Reap(ctx context.Context, _ desktopvm.Ownership) error {
	p.supervisor.Revoke(0)
	return p.supervisor.Await(ctx)
}
func (p *stopRPCProvider) Cleanup(ctx context.Context, _ desktopvm.Ownership) error {
	close(p.cleanupEntered)
	select {
	case <-p.cleanupRelease:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func releaseStopRPC(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}
func stopRPCFixture(t *testing.T) (*desktopvm.Bridge, *desktopvm.Broker, *stopRPCProvider, desktopvm.Handle, desktopvm.ProvisionRequest) {
	t.Helper()
	clock := hostClock{Boot: "rpc-fixture"}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	p := &stopRPCProvider{clock: clock, worker: &stopRPCWorker{
		configured: make(chan struct{}), configureRelease: make(chan struct{}), killed: make(chan struct{}), waitEntered: make(chan struct{}), waitRelease: make(chan struct{}),
	}, cleanupEntered: make(chan struct{}), cleanupRelease: make(chan struct{})}
	broker, err := desktopvm.NewBroker(desktopvm.Config{Directory: filepath.Join(t.TempDir(), "journal"), InstallationID: "install", PublicKey: pub, Provider: p, Clock: clock, Limits: desktopvm.Limits{
		MaxQueued: 2, MaxRecords: 20, CPUs: 2, MemoryBytes: 1024, DiskBytes: 1024, OutputBytes: 1024, FileBytes: 1024, Files: 2, MaxDuration: time.Minute,
	}})
	require.NoError(t, err)
	t.Cleanup(func() {
		releaseStopRPC(p.worker.configureRelease)
		releaseStopRPC(p.worker.waitRelease)
		releaseStopRPC(p.cleanupRelease)
		require.NoError(t, broker.Close())
		if p.client != nil {
			closeLogged(p.client.client)
			<-p.served
		}
	})
	r := desktopvm.ProvisionRequest{Scope: executionlease.Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "digest"}, AbsoluteExpiry: clock.Now().Wall.Add(time.Minute), Resources: desktopvm.Resources{CPUs: 1, MemoryBytes: 1024, DiskBytes: 1024}}
	h, err := broker.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	challenge, err := broker.ExecutionChallenge(context.Background(), h, r.Scope, r.AbsoluteExpiry)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	require.NoError(t, err)
	now := clock.Now().Wall
	payload, err := json.Marshal(executionlease.Claims{RenewalRequest: challenge, Generation: 1, Sequence: 1, IssuedAt: now, ExpiresAt: now.Add(10 * time.Second)})
	require.NoError(t, err)
	signed, err := signer.Sign(payload)
	require.NoError(t, err)
	token, err := signed.CompactSerialize()
	require.NoError(t, err)
	require.NoError(t, broker.AcceptExecutionGrant(context.Background(), h, executionlease.Grant{Signed: token}))
	identity, err := desktopvm.NewBridgeIdentity()
	require.NoError(t, err)
	authority, err := desktopvm.NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := desktopvm.NewBridge(desktopvm.BridgeConfig{Broker: broker, Authority: authority, Profile: desktopvm.Profile{ManifestSHA256: strings.Repeat("a", 64)}})
	require.NoError(t, err)
	return bridge, broker, p, h, r
}

func TestProxyCanceledStartDoesNotSubmitRPC(t *testing.T) {
	_, _, p, _, r := stopRPCFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := p.conn.writes.Load()
	require.ErrorIs(t, p.client.Start(ctx, r.Resources), context.Canceled)
	require.Equal(t, before, p.conn.writes.Load(), "canceled host work must not submit a worker Start request")
}

func TestLocalStopSubmittedRPCRequiresRevokeTerminationAndCleanup(t *testing.T) {
	bridge, broker, p, h, r := stopRPCFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- p.client.Start(ctx, r.Resources) }()
	<-p.worker.configured // The real supervisorRPC.Start is now using Background.
	cancel()
	select {
	case err := <-started:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("host Start did not return after cancellation")
	}
	state := p.client.Snapshot()
	require.Equal(t, desktopvm.Starting, state.Phase)
	require.False(t, state.Revoked, "host context cancellation cannot cancel submitted worker RPC")
	bridge.BeginLocalStop()
	<-p.worker.killed // Actual independent Revoke reached the worker-side supervisor.
	bounded, cancelBound := context.WithTimeout(context.Background(), 20*time.Millisecond)
	require.ErrorIs(t, bridge.CompleteLocalStop(bounded), context.DeadlineExceeded)
	cancelBound()
	require.Zero(t, p.worker.starts.Load())
	require.True(t, p.client.Snapshot().TerminatedAt.IsZero(), "blocked configuration has not drained")
	select {
	case <-p.cleanupEntered:
		t.Fatal("cleanup preceded positive termination")
	default:
	}

	stopCtx, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelStop()
	stopped := make(chan error, 1)
	go func() { stopped <- bridge.CompleteLocalStop(stopCtx) }()
	releaseStopRPC(p.worker.configureRelease)
	<-p.worker.waitEntered
	require.True(t, p.client.Snapshot().TerminatedAt.IsZero(), "Kill acknowledgement is not Wait proof")
	releaseStopRPC(p.worker.waitRelease)
	<-p.cleanupEntered
	state, err := broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, desktopvm.Terminated, state.Phase)
	require.False(t, state.TerminatedAt.IsZero())
	require.True(t, state.CleanedAt.IsZero())
	select {
	case err := <-stopped:
		t.Fatalf("stop acknowledged before cleanup: %v", err)
	default:
	}
	releaseStopRPC(p.cleanupRelease)
	require.NoError(t, <-stopped)
	require.NoError(t, bridge.PublishCleanupOnly())
	require.True(t, bridge.CleanupOnly())
	state, err = broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, desktopvm.Gone, state.Phase)
	require.False(t, state.TerminatedAt.IsZero())
	require.False(t, state.CleanedAt.IsZero())
	require.Zero(t, p.worker.starts.Load())
}
