package desktopvm

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	"github.com/stretchr/testify/require"
	"io"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBridgeOwnershipAndMissingGrant(t *testing.T) {
	b, _, _, r, _, _ := setup(t)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{Image: "sha256:fc9388ded77e92a136dc872ea4cc70b7422d43117fac2d7f60c333484320a6c3", ManifestSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}})
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(bridge)
	server.TLS = auth.TLSConfig()
	server.StartTLS()
	defer server.Close()
	cfg, err := identity.ClientTLSConfig()
	require.NoError(t, err)
	// httptest uses its own address, but the pinned name remains authoritative.
	cfg.MinVersion = tls.VersionTLS13
	c, err := NewBridgeClient(server.URL, cfg)
	require.NoError(t, err)
	req := BridgeRequest{Scope: r.Scope}
	response, err := c.Call(context.Background(), "recover", req)
	require.NoError(t, err)
	req.Handle = response.Handle
	for _, field := range []string{"installation", "owner", "attempt", "policy"} {
		changed := req
		switch field {
		case "installation":
			changed.Scope.InstallationID = "other"
		case "owner":
			changed.Scope.OwnerUID = "other"
		case "attempt":
			changed.Scope.AttemptID = "other"
		case "policy":
			changed.Scope.PolicyDigest = "other"
		}
		_, err = c.Call(context.Background(), "status", changed)
		require.Error(t, err, field)
	}
	_, err = c.Call(context.Background(), "exec", req)
	require.Error(t, err, "exec without grant must fail")
	require.NoError(t, bridge.RevokeInstallation(context.Background(), "credential pulled"))
	late := r.Scope
	late.ToolCallUID = "late-call"
	_, lateErr := b.Recover(context.Background(), late)
	require.Error(t, lateErr, "revocation must close admission even for an already authenticated request")
	_, err = c.Call(context.Background(), "status", req)
	require.Error(t, err)
	// Local trusted admin authority survives execution credential revocation.
	require.NoError(t, bridge.Destroy(context.Background(), req.Handle))
	state, err := b.Status(context.Background(), req.Handle)
	require.NoError(t, err)
	require.Equal(t, Gone, state.Phase)
}

type bridgeGuestProvider struct {
	*fakeProvider
	root  string
	calls int
	conn  io.ReadWriteCloser
}

func (p *bridgeGuestProvider) Guest(ctx context.Context, o Ownership) (io.ReadWriteCloser, error) {
	p.calls++
	if !p.w.alive() {
		return nil, fmt.Errorf("guest not acknowledged")
	}
	a, b := net.Pipe()
	p.conn = a
	go func() {
		err := vmguest.Serve(context.Background(), b, vmguest.Limits{Root: p.root, MaxFrame: vmguest.MaxFrame, MaxInputBytes: 256 << 10, MaxOutputBytes: 2 << 20, MaxFileBytes: 1024, MaxFiles: 8})
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
			slog.Info("test guest stopped", "error", err)
		}
	}()
	return &singleCloseConn{Conn: a}, nil
}
func TestBridgeFilesAndDispatch(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	b.cfg.Limits.CPUs = 2
	b.cfg.Limits.MemoryBytes = 3 << 30
	b.cfg.Limits.DiskBytes = 12 << 30
	b.cfg.Limits.Files = 8
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	guest := &bridgeGuestProvider{fakeProvider: p, root: root}
	b.cfg.Provider = guest
	profile := Profile{Image: "sha256:fc9388ded77e92a136dc872ea4cc70b7422d43117fac2d7f60c333484320a6c3", ManifestSHA256: strings.Repeat("a", 64)}
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: profile})
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(bridge)
	server.TLS = auth.TLSConfig()
	server.StartTLS()
	defer server.Close()
	cfg, err := identity.ClientTLSConfig()
	require.NoError(t, err)
	c, err := NewBridgeClient(server.URL, cfg)
	require.NoError(t, err)
	h := authorize(t, b, r, key, 1)
	invocation := sandboxkinds.InvocationRequest{ToolCallUID: types.UID(r.Scope.ToolCallUID), OwnerUID: types.UID(r.Scope.OwnerUID), AttemptID: r.Scope.AttemptID, PolicyDigest: r.Scope.PolicyDigest, AbsoluteDeadline: r.AbsoluteExpiry, EnsureRequest: sandboxkinds.EnsureRequest{
		Session: &api.SpiceboxSession{Spec: api.SpiceboxSessionSpec{Workspace: api.WorkspaceConfig{Mode: api.WorkspaceIsolated}}},
		Class:   api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Image: profile.Image, Resources: api.SpiceboxResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("3Gi"), EphemeralStorage: resource.MustParse("12Gi")}},
		Config:  &apiextensions.JSON{Raw: []byte(`{"profile":"offline-kind-v1","manifestSHA256":"` + profile.ManifestSHA256 + `"}`)},
	}}
	invocation.Session.Spec.IdleTTL = &metav1.Duration{Duration: time.Hour}
	require.Error(t, profile.Validate(invocation), "custom session timing must not be silently accepted")
	invocation.Session.Spec.IdleTTL = nil
	invocation.Session.Status.ResolvedToolchains = []api.ToolchainMount{{}}
	require.Error(t, profile.Validate(invocation), "resolved overlays are unsupported")
	invocation.Session.Status.ResolvedToolchains = nil
	req := BridgeRequest{Handle: h, Scope: r.Scope, Invocation: &invocation}
	originalConfig := invocation.Config
	invocation.Config = &apiextensions.JSON{Raw: []byte(`{"profile":"unapproved","manifestSHA256":"` + profile.ManifestSHA256 + `"}`)}
	_, err = c.Call(context.Background(), "ensure", req)
	require.Error(t, err, "host must reject an unapproved profile before provisioning")
	invocation.Config = originalConfig
	originalImage := invocation.Class.Image
	invocation.Class.Image = "sha256:" + strings.Repeat("b", 64)
	_, err = c.Call(context.Background(), "ensure", req)
	require.Error(t, err, "host must bind class image to its trusted catalog")
	invocation.Class.Image = originalImage
	_, err = c.Call(context.Background(), "ensure", req)
	require.NoError(t, err)
	req.Invocation = nil
	req.Path = "input.txt"
	_, err = c.File(context.Background(), "put", req, []byte("input"), 1024)
	require.NoError(t, err)
	data, err := c.File(context.Background(), "get", req, nil, 1024)
	require.NoError(t, err)
	require.Equal(t, "input", string(data))
	req.Command = []string{"/usr/bin/printf", "bounded-output"}
	out, err := c.Call(context.Background(), "exec", req)
	require.NoError(t, err)
	require.Equal(t, "bounded-output", string(out.Result.Stdout))
	req.Command = []string{"/usr/bin/printf", "different"}
	_, err = c.Call(context.Background(), "exec", req)
	require.Error(t, err)
	require.Equal(t, 1, guest.calls, "no reconnect or new guest binding")
	require.NoError(t, bridge.Destroy(context.Background(), h))
	require.NoError(t, bridge.Destroy(context.Background(), h), "teardown remains idempotent after stream closure")
}

type slowCloseConn struct {
	net.Conn
	entered chan struct{}
	release chan struct{}
}

func (c *slowCloseConn) Close() error { close(c.entered); <-c.release; return c.Conn.Close() }
func TestBridgeRevokesComputationBeforeClosingSlowTransport(t *testing.T) {
	b, _, _, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{Image: "sha256:" + strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64)}})
	require.NoError(t, err)
	local, peer := net.Pipe()
	defer peer.Close()
	slow := &slowCloseConn{Conn: local, entered: make(chan struct{}), release: make(chan struct{})}
	require.NoError(t, auth.Track(slow))
	done := make(chan error, 1)
	go func() { done <- bridge.RevokeInstallation(context.Background(), "test") }()
	<-slow.entered
	st, err := b.Status(context.Background(), h)
	close(slow.release)
	require.NoError(t, err)
	require.True(t, st.Revoked, "slow TLS close must not delay physical revocation")
	require.NoError(t, <-done)
}

// Match os.File's non-idempotent Close behavior, unlike net.Pipe.
type singleCloseConn struct {
	net.Conn
	mu     sync.Mutex
	closed bool
}

func (c *singleCloseConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return os.ErrClosed
	}
	c.closed = true
	return c.Conn.Close()
}

func TestBridgeLostDeniedResponseDoesNotCloseAnotherOwner(t *testing.T) {
	b, _, _, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{Image: "sha256:" + strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64)}})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge.guests.Store(h, &guestBinding{ctx: ctx, cancel: cancel})
	wrong := r.Scope
	wrong.OwnerUID = "other-owner"
	bridge.transportFailure(BridgeRequest{Handle: h, Scope: wrong}, io.ErrClosedPipe)
	require.NoError(t, ctx.Err(), "lost denial response must not mutate a foreign binding")
}

func TestBridgeRevocationBypassesContendedJournal(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{Image: "sha256:fc9388ded77e92a136dc872ea4cc70b7422d43117fac2d7f60c333484320a6c3", ManifestSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}})
	require.NoError(t, err)
	b.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- bridge.RevokeInstallation(context.Background(), "trust unavailable") }()
	select {
	case <-p.w.killed:
	case <-time.After(time.Second):
		b.mu.Unlock()
		<-done
		t.Fatal("journal contention prevented physical revocation")
	}
	b.mu.Unlock()
	require.NoError(t, <-done)
}

func TestBridgeRevocationFencesLateSupervisorPublication(t *testing.T) {
	b, p, _, r, _, _ := setup(t)
	h, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	blocked := &blockedOpenProvider{Provider: p, entered: make(chan struct{}), release: make(chan struct{})}
	b.cfg.Provider = blocked
	release := sync.OnceFunc(func() { close(blocked.release) })
	defer release()
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{Image: "sha256:fc9388ded77e92a136dc872ea4cc70b7422d43117fac2d7f60c333484320a6c3", ManifestSHA256: strings.Repeat("a", 64)}})
	require.NoError(t, err)
	challenge := make(chan error, 1)
	go func() {
		_, err := b.ExecutionChallenge(context.Background(), h, r.Scope, r.AbsoluteExpiry)
		challenge <- err
	}()
	<-blocked.entered
	stopped := make(chan error, 1)
	go func() { stopped <- bridge.RevokeInstallation(context.Background(), "installation stop") }()
	require.Eventually(t, func() bool { auth.mu.Lock(); defer auth.mu.Unlock(); return auth.revoked }, time.Second, time.Millisecond)
	release()
	require.Error(t, <-challenge, "late publication must not issue a challenge after installation latch")
	require.NoError(t, <-stopped)
	require.False(t, p.w.alive())
}

func TestHTTPRevokeBypassesJournalAndDeniesForeignScope(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{ManifestSHA256: strings.Repeat("a", 64)}})
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(bridge)
	server.TLS = auth.TLSConfig()
	server.StartTLS()
	defer server.Close()
	cfg, err := identity.ClientTLSConfig()
	require.NoError(t, err)
	c, err := NewBridgeClient(server.URL, cfg)
	require.NoError(t, err)
	req := BridgeRequest{Scope: r.Scope, Handle: h, Revocation: RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 2}}
	for _, field := range []string{"installation", "owner", "call", "attempt", "policy"} {
		foreign := req
		switch field {
		case "installation":
			foreign.Scope.InstallationID = "foreign"
		case "owner":
			foreign.Scope.OwnerUID = "foreign"
			foreign.Revocation.OwnerUID = "foreign"
		case "call":
			foreign.Scope.ToolCallUID = "foreign"
		case "attempt":
			foreign.Scope.AttemptID = "foreign"
			foreign.Revocation.AttemptID = "foreign"
		case "policy":
			foreign.Scope.PolicyDigest = "foreign"
		}
		_, err = c.Call(context.Background(), "revoke", foreign)
		require.Error(t, err, field)
		require.True(t, p.w.alive(), "foreign revoke must not terminate this owner")
	}
	b.mu.Lock()
	done := make(chan error, 1)
	go func() { _, err := c.Call(context.Background(), "revoke", req); done <- err }()
	select {
	case <-p.w.killed:
	case <-time.After(time.Second):
		b.mu.Unlock()
		<-done
		t.Fatal("authenticated revoke waited for journal before physical stop")
	}
	b.mu.Unlock()
	require.NoError(t, <-done)
}

func TestDirectBridgeDestroyStopsBeforeBlockedGuestClose(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{ManifestSHA256: strings.Repeat("a", 64)}})
	require.NoError(t, err)
	local, peer := net.Pipe()
	defer peer.Close()
	slow := &slowCloseConn{Conn: local, entered: make(chan struct{}), release: make(chan struct{})}
	c, err := vmguest.NewClient(slow, string(h), vmguest.Limits{MaxFrame: vmguest.MaxFrame, MaxInputBytes: 256 << 10, MaxOutputBytes: 1024, MaxFileBytes: 1024, MaxFiles: 8}, vmguest.HostGates{
		BeginDispatch: func(context.Context, string) (bool, error) { return true, nil }, ReserveOutput: func(context.Context, int64) error { return nil }, ReserveFile: func(context.Context, int64) error { return nil },
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge.guests.Store(h, &guestBinding{ctx: ctx, cancel: cancel, client: c})
	done := make(chan error, 1)
	go func() { done <- bridge.Destroy(context.Background(), h) }()
	<-slow.entered
	stopped := !p.w.alive()
	close(slow.release)
	require.NoError(t, <-done)
	require.True(t, stopped, "direct Destroy must physically stop before guest Close")
}
