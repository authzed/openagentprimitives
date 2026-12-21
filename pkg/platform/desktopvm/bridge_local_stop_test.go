package desktopvm

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"io"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func stoppedBridgeFixture(t *testing.T) (*Bridge, BridgeRequest) {
	t.Helper()
	b, _, _, r, _, _ := setup(t)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{ManifestSHA256: strings.Repeat("a", 64)}})
	require.NoError(t, err)
	h, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	return bridge, BridgeRequest{Handle: h, Scope: r.Scope, Revocation: RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 2}}
}
func TestLocalStopMethodMatrixAndAbsorbingRevoke(t *testing.T) {
	b, req := stoppedBridgeFixture(t)
	b.BeginLocalStop()
	for _, method := range []string{"/recover", "/status", "/destroy", "/revoke"} {
		_, err := b.call(context.Background(), method, req)
		require.Error(t, err, method)
	}
	require.NoError(t, b.CompleteLocalStop(context.Background()))
	require.NoError(t, b.PublishCleanupOnly())
	for _, method := range []string{"/recover", "/revoke", "/destroy", "/status"} {
		_, err := b.call(context.Background(), method, req)
		require.NoError(t, err, method)
	}
	for _, method := range []string{"/challenge", "/grant", "/ensure", "/exec", "/stream", "/put", "/get"} {
		_, err := b.call(context.Background(), method, req)
		require.EqualError(t, err, "execution disabled by local stop", method)
		for _, field := range []string{"installation", "owner", "toolcall", "attempt", "policy"} {
			wrong := req
			switch field {
			case "installation":
				wrong.Scope.InstallationID = "other"
			case "owner":
				wrong.Scope.OwnerUID = "other"
			case "toolcall":
				wrong.Scope.ToolCallUID = "other"
			case "attempt":
				wrong.Scope.AttemptID = "other"
			case "policy":
				wrong.Scope.PolicyDigest = "other"
			}
			_, err = b.call(context.Background(), method, wrong)
			require.Error(t, err)
			require.NotEqual(t, "execution disabled by local stop", err.Error(), field)
		}
	}
	unknown := req
	unknown.Scope.ToolCallUID = "unknown"
	_, err := b.call(context.Background(), "/recover", unknown)
	require.EqualError(t, err, "unknown recovery denied by local stop")
	require.Len(t, b.cfg.Broker.attempts, 1)
	_, err = b.call(context.Background(), "/unknown", req)
	require.EqualError(t, err, "unknown bridge operation")
	require.NoError(t, b.RevokeInstallation(context.Background(), "lost trust"))
	b.BeginLocalStop()
	require.Error(t, b.PublishCleanupOnly())
	for _, method := range []string{"/recover", "/status", "/exec"} {
		_, err = b.call(context.Background(), method, req)
		require.Error(t, err)
		require.NotEqual(t, "execution disabled by local stop", err.Error())
	}
}
func TestBridgeRetirementCancelsAndDrainsEntrants(t *testing.T) {
	b, _ := stoppedBridgeFixture(t)
	ctx, release, err := b.enter(context.Background())
	require.NoError(t, err)
	deadline, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, b.Retire(deadline), context.DeadlineExceeded)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	_, _, err = b.enter(context.Background())
	require.Error(t, err)
	release()
	require.NoError(t, b.Retire(context.Background()))
}

func TestStoppedFileHasFailureStatusBeforeReadingBody(t *testing.T) {
	b, req := stoppedBridgeFixture(t)
	b.BeginLocalStop()
	req.Path = "input"
	data, err := json.Marshal(req)
	require.NoError(t, err)
	for _, method := range []string{"/put", "/get"} {
		request := httptest.NewRequest(http.MethodPost, method, &panicReader{})
		request.Header.Set("X-OAP-Invocation", base64.RawURLEncoding.EncodeToString(data))
		w := httptest.NewRecorder()
		b.file(w, request)
		require.Equal(t, http.StatusForbidden, w.Code)
		var response BridgeResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.Equal(t, localStopError, response.Error)
	}
}

type panicReader struct{}

func (*panicReader) Read([]byte) (int, error) { panic("denied request read its body") }

type delayedGuestProvider struct {
	*fakeProvider
	entered, release chan struct{}
	conn             io.ReadWriteCloser
}

func (p *delayedGuestProvider) Guest(context.Context, Ownership) (io.ReadWriteCloser, error) {
	close(p.entered)
	<-p.release
	return p.conn, nil
}
func TestLocalStopClosesLateGuestConnection(t *testing.T) {
	b, req := stoppedBridgeFixture(t)
	raw, peer := net.Pipe()
	defer peer.Close()
	provider := &delayedGuestProvider{fakeProvider: b.cfg.Broker.cfg.Provider.(*fakeProvider), entered: make(chan struct{}), release: make(chan struct{}), conn: raw}
	b.cfg.Broker.cfg.Provider = provider
	done := make(chan error, 1)
	go func() { _, err := b.boundGuest(context.Background(), req.Handle); done <- err }()
	<-provider.entered
	b.BeginLocalStop()
	close(provider.release)
	require.Error(t, <-done)
	_, err := peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

type delayedReadConn struct {
	net.Conn
	delayed          atomic.Bool
	once             sync.Once
	entered, release chan struct{}
}

func (c *delayedReadConn) Read(p []byte) (int, error) {
	if c.delayed.Load() {
		c.once.Do(func() { close(c.entered) })
		<-c.release
		return 0, io.EOF
	}
	return c.Conn.Read(p)
}

type readyGuestProvider struct {
	key ed25519.PrivateKey
	*fakeProvider
	conn io.ReadWriteCloser
}

func (p *readyGuestProvider) Guest(context.Context, Ownership) (io.ReadWriteCloser, error) {
	return p.conn, nil
}
func readyStoppedFixture(t *testing.T) (*Bridge, BridgeRequest, *delayedReadConn, string) {
	t.Helper()
	b, p, _, r, key, _ := setup(t)
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	bridge, err := NewBridge(BridgeConfig{Broker: b, Authority: auth, Profile: Profile{ManifestSHA256: strings.Repeat("a", 64)}})
	require.NoError(t, err)
	h := authorize(t, b, r, key, 1)
	_, err = b.Ensure(context.Background(), r)
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	a, z := net.Pipe()
	conn := &delayedReadConn{Conn: a, entered: make(chan struct{}), release: make(chan struct{})}
	b.cfg.Provider = &readyGuestProvider{fakeProvider: p, conn: conn, key: key}
	guestDone := make(chan error, 1)
	go func() {
		guestDone <- vmguest.Serve(context.Background(), z, vmguest.Limits{Root: root, MaxFrame: vmguest.MaxFrame, MaxInputBytes: 256 << 10, MaxOutputBytes: 1024, MaxFileBytes: 1024, MaxFiles: 2})
	}()
	t.Cleanup(func() {
		require.NoError(t, bridge.closeGuest(h))
		err := <-guestDone
		if err != nil {
			t.Logf("synthetic guest closed: %v", err)
		}
	})
	_, err = bridge.boundGuest(context.Background(), h)
	require.NoError(t, err)
	return bridge, BridgeRequest{Handle: h, Scope: r.Scope, Command: []string{"/usr/bin/printf", "ok"}}, conn, root
}
func TestLocalStopExecResultDecision(t *testing.T) {
	t.Run("stop wins guest EOF", func(t *testing.T) {
		b, req, conn, _ := readyStoppedFixture(t)
		conn.delayed.Store(true)
		result := make(chan error, 1)
		go func() { _, err := b.call(context.Background(), "/exec", req); result <- err }()
		<-conn.entered
		b.BeginLocalStop()
		close(conn.release)
		require.EqualError(t, <-result, localStopError)
	})
	t.Run("committed result stays successful", func(t *testing.T) {
		b, req, _, _ := readyStoppedFixture(t)
		out, err := b.call(context.Background(), "/exec", req)
		require.NoError(t, err)
		b.BeginLocalStop()
		require.Equal(t, int32(0), out.Result.ExitCode)
		require.Equal(t, "ok", string(out.Result.Stdout))
	})
	t.Run("unrelated EOF stays unrelated", func(t *testing.T) {
		b, req, conn, _ := readyStoppedFixture(t)
		conn.delayed.Store(true)
		close(conn.release)
		_, err := b.call(context.Background(), "/exec", req)
		require.Error(t, err)
		require.NotEqual(t, localStopError, err.Error())
	})
}

type delayedBody struct {
	entered, release chan struct{}
	once             sync.Once
	cancelCloses     bool
}

func (b *delayedBody) Read([]byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return 0, io.EOF
}
func (b *delayedBody) Close() error {
	if b.cancelCloses {
		select {
		case <-b.release:
		default:
			close(b.release)
		}
	}
	return nil
}
func TestLocalStopDelayedPutDoesNotPublishFile(t *testing.T) {
	b, req, _, root := readyStoppedFixture(t)
	req.Path = "late-file"
	data, err := json.Marshal(req)
	require.NoError(t, err)
	body := &delayedBody{entered: make(chan struct{}), release: make(chan struct{})}
	request := httptest.NewRequest(http.MethodPost, "/put", body)
	request.Header.Set("X-OAP-Invocation", base64.RawURLEncoding.EncodeToString(data))
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); b.file(w, request) }()
	<-body.entered
	b.BeginLocalStop()
	close(body.release)
	<-done
	require.Equal(t, http.StatusForbidden, w.Code)
	var response BridgeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Equal(t, localStopError, response.Error)
	_, err = os.Stat(filepath.Join(root, req.Path))
	require.True(t, os.IsNotExist(err))
}
func TestBridgeRetirementDrainsSlowHTTPBody(t *testing.T) {
	b, _ := stoppedBridgeFixture(t)
	// Use the exact provisioned certificate with a synthetic verified TLS state.
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	auth, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	b.cfg.Authority = auth
	pair, err := tls.X509KeyPair(identity.ClientCertificate, identity.ClientKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	require.NoError(t, err)
	body := &delayedBody{entered: make(chan struct{}), release: make(chan struct{}), cancelCloses: true}
	request := httptest.NewRequest(http.MethodPost, "/status", body)
	request.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}, PeerCertificates: []*x509.Certificate{cert}}
	done := make(chan struct{})
	go func() { defer close(done); b.ServeHTTP(httptest.NewRecorder(), request) }()
	<-body.entered
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, b.Retire(ctx))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("HTTP handler did not return after drain")
	}
}

type delayedAccept struct {
	returnContextError bool
	ctx                context.Context
	acceptErr          error
	SupervisorClient
	entered, release chan struct{}
}

func (s *delayedAccept) Accept(ctx context.Context, g executionlease.Grant) error {
	err := s.SupervisorClient.Accept(ctx, g)
	s.ctx = ctx
	s.acceptErr = err
	close(s.entered)
	<-s.release
	if s.returnContextError {
		return errors.Join(err, ctx.Err())
	}
	return err
}
func lateGrantFixture(t *testing.T) (*Bridge, BridgeRequest, *delayedAccept) {
	t.Helper()
	b, req, _, _ := readyStoppedFixture(t)
	a := b.cfg.Broker.attempts[req.Handle]
	challenge, err := b.cfg.Broker.ExecutionChallenge(context.Background(), req.Handle, req.Scope, a.record.AbsoluteExpiry)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: b.cfg.Broker.cfg.Provider.(*readyGuestProvider).key}, nil)
	require.NoError(t, err)
	now := b.cfg.Broker.clock.Now().Wall
	payload, err := json.Marshal(executionlease.Claims{RenewalRequest: challenge, Generation: 1, Sequence: 2, IssuedAt: now, ExpiresAt: now.Add(10 * time.Second)})
	require.NoError(t, err)
	signed, err := signer.Sign(payload)
	require.NoError(t, err)
	token, err := signed.CompactSerialize()
	require.NoError(t, err)
	req.Grant = executionlease.Grant{Signed: token}
	delayed := &delayedAccept{SupervisorClient: a.supervisor, entered: make(chan struct{}), release: make(chan struct{})}
	a.supervisor = delayed
	return b, req, delayed
}
func TestLocalStopLateGrantResultDenied(t *testing.T) {
	b, req, delayed := lateGrantFixture(t)
	result := make(chan error, 1)
	go func() { _, err := b.call(context.Background(), "/grant", req); result <- err }()
	<-delayed.entered
	require.NoError(t, delayed.acceptErr, "grant succeeded before delaying its response")
	b.BeginLocalStop()
	canceled := delayed.ctx.Err()
	close(delayed.release)
	require.ErrorIs(t, canceled, context.Canceled, "fence must synchronously cancel admitted unsafe work")
	require.EqualError(t, <-result, localStopError)
}

func TestLocalStopAdmittedCallerDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		caller    string
		stopFirst bool
	}{
		{name: "bridge cancellation retains stop diagnostic", stopFirst: true},
		{name: "caller cancellation before stop", caller: "cancel"},
		{name: "caller cancellation after stop", caller: "cancel", stopFirst: true},
		{name: "caller deadline before stop", caller: "deadline"},
		{name: "caller deadline after stop", caller: "deadline", stopFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, req, delayed := lateGrantFixture(t)
			delayed.returnContextError = true
			var caller context.Context
			var cancel context.CancelFunc
			if tc.caller == "deadline" {
				caller, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			} else {
				caller, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			result := make(chan error, 1)
			go func() { _, err := b.call(caller, "/grant", req); result <- err }()
			<-delayed.entered
			if tc.stopFirst {
				b.BeginLocalStop()
			}
			if tc.caller == "deadline" {
				<-caller.Done()
			} else if tc.caller == "cancel" {
				cancel()
			}
			if !tc.stopFirst {
				b.BeginLocalStop()
			}
			close(delayed.release)
			if caller.Err() != nil {
				require.ErrorIs(t, <-result, caller.Err())
			} else {
				require.EqualError(t, <-result, localStopError)
			}
		})
	}
}

type lateSupervisorProvider struct {
	*fakeProvider
	entered, release chan struct{}
}

func (p *lateSupervisorProvider) Open(ctx context.Context, spec WorkerSpec) (SupervisorClient, error) {
	supervisor, err := p.fakeProvider.Open(ctx, spec)
	close(p.entered)
	<-p.release
	return supervisor, err
}
func TestLocalStopFencesLateSupervisorWithoutJournalLock(t *testing.T) {
	b, req := stoppedBridgeFixture(t)
	provider := &lateSupervisorProvider{fakeProvider: b.cfg.Broker.cfg.Provider.(*fakeProvider), entered: make(chan struct{}), release: make(chan struct{})}
	b.cfg.Broker.cfg.Provider = provider
	req.Expiry = b.cfg.Broker.clock.Now().Wall.Add(time.Minute)
	result := make(chan error, 1)
	go func() { _, err := b.call(context.Background(), "/challenge", req); result <- err }()
	<-provider.entered // Open holds broker.mu across this delayed publication.
	fenced := make(chan struct{})
	go func() { b.BeginLocalStop(); close(fenced) }()
	select {
	case <-fenced:
	case <-time.After(time.Second):
		t.Fatal("physical fence waited on journal lock")
	}
	close(provider.release)
	require.EqualError(t, <-result, localStopError)
	supervisor := b.cfg.Broker.attempts[req.Handle].supervisor
	require.True(t, supervisor.Snapshot().Revoked)
}
func TestLocalStopLateEnsureCannotStartOrPublishSuccess(t *testing.T) {
	broker, p, _, r, key, _ := setup(t)
	broker.cfg.Limits.CPUs = 2
	broker.cfg.Limits.MemoryBytes = 3 << 30
	broker.cfg.Limits.DiskBytes = 12 << 30
	r.Resources = Resources{CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30}
	h := authorize(t, broker, r, key, 1)
	p.w.configureStarted = make(chan struct{})
	p.w.configureRelease = make(chan struct{})
	identity, err := NewBridgeIdentity()
	require.NoError(t, err)
	authority, err := NewBridgeAuthority("install", identity)
	require.NoError(t, err)
	profile := Profile{Image: "sha256:" + strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64)}
	bridge, err := NewBridge(BridgeConfig{Broker: broker, Authority: authority, Profile: profile})
	require.NoError(t, err)
	inv := sandboxkinds.InvocationRequest{ToolCallUID: types.UID(r.Scope.ToolCallUID), OwnerUID: types.UID(r.Scope.OwnerUID), AttemptID: r.Scope.AttemptID, PolicyDigest: r.Scope.PolicyDigest, AbsoluteDeadline: r.AbsoluteExpiry, EnsureRequest: sandboxkinds.EnsureRequest{
		Session: &api.SpiceboxSession{Spec: api.SpiceboxSessionSpec{Workspace: api.WorkspaceConfig{Mode: api.WorkspaceIsolated}}},
		Class:   api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Image: profile.Image, Resources: api.SpiceboxResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("3Gi"), EphemeralStorage: resource.MustParse("12Gi")}},
		Config:  &apiextensions.JSON{Raw: []byte(`{"profile":"offline-kind-v1","manifestSHA256":"` + profile.ManifestSHA256 + `"}`)},
	}}
	result := make(chan error, 1)
	go func() {
		_, err := bridge.call(context.Background(), "/ensure", BridgeRequest{Handle: h, Scope: r.Scope, Invocation: &inv})
		result <- err
	}()
	<-p.w.configureStarted
	bridge.BeginLocalStop()
	close(p.w.configureRelease)
	require.EqualError(t, <-result, localStopError)
	p.w.mu.Lock()
	starts := p.w.starts
	p.w.mu.Unlock()
	require.Zero(t, starts)
}

func TestLocalStopDoesNotRelabelCallerDeadlineOrCancellation(t *testing.T) {
	b, req := stoppedBridgeFixture(t)
	b.BeginLocalStop()
	deadline, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, ctx := range []context.Context{deadline, canceled} {
		_, err := b.call(ctx, "/exec", req)
		require.ErrorIs(t, err, ctx.Err())
	}
}

type delayedCleanupProvider struct {
	*fakeProvider
	ctx              context.Context
	entered, release chan struct{}
}

func (p *delayedCleanupProvider) Cleanup(ctx context.Context, _ Ownership) error {
	p.ctx = ctx
	close(p.entered)
	<-p.release
	return nil
}
func TestRetirementDrainsAdmittedManagement(t *testing.T) {
	b, req := stoppedBridgeFixture(t)
	p := &delayedCleanupProvider{fakeProvider: b.cfg.Broker.cfg.Provider.(*fakeProvider), entered: make(chan struct{}), release: make(chan struct{})}
	b.cfg.Broker.cfg.Provider = p
	done := make(chan error, 1)
	go func() { _, err := b.call(context.Background(), "/destroy", req); done <- err }()
	<-p.entered
	b.BeginLocalStop()
	callerErr := p.ctx.Err()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, b.Retire(ctx), context.DeadlineExceeded)
	close(p.release)
	require.NoError(t, callerErr, "local stop must leave admitted cleanup active")
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, b.Retire(context.Background()))
}

// A blocked control connection must not serialize containment of other workers.
type stalledRevoke struct {
	SupervisorClient
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (s *stalledRevoke) Revoke(uint64) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
	}
	if s.release != nil {
		<-s.release
	}
}
func TestLocalStopIndependentRevokeDeliveriesAndRetirement(t *testing.T) {
	b, _ := stoppedBridgeFixture(t)
	slow := &stalledRevoke{entered: make(chan struct{}), release: make(chan struct{})}
	fast := &stalledRevoke{entered: make(chan struct{})}
	b.cfg.Broker.live.Store(Handle("slow"), &attempt{supervisor: slow})
	b.cfg.Broker.live.Store(Handle("fast"), &attempt{supervisor: fast})
	guestCtx, cancelGuest := context.WithCancel(context.Background())
	defer cancelGuest()
	b.guests.Store(Handle("guest"), &guestBinding{cancel: cancelGuest})
	fenced := make(chan struct{})
	go func() { b.BeginLocalStop(); close(fenced) }()
	defer func() {
		close(slow.release)
		<-fenced
		require.NoError(t, b.Retire(context.Background()))
		b.BeginLocalStop()
		require.Equal(t, int32(1), slow.calls.Load())
		require.Equal(t, int32(1), fast.calls.Load())
		b.cfg.Broker.live.Delete(Handle("slow"))
		b.cfg.Broker.live.Delete(Handle("fast"))
	}()
	<-slow.entered
	select {
	case <-fenced:
	case <-time.After(time.Second):
		t.Fatal("initial fence waited for stalled supervisor transport")
	}
	select {
	case <-fast.entered:
	case <-time.After(time.Second):
		t.Fatal("other supervisor was not revoked independently")
	}
	require.ErrorIs(t, guestCtx.Err(), context.Canceled)
	b.BeginLocalStop()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, b.CompleteLocalStop(ctx), context.DeadlineExceeded, "cleanup must join the initial delivery before durable observations")
	require.ErrorIs(t, b.Retire(ctx), context.DeadlineExceeded, "retirement must retain ownership of the stalled delivery")
	require.Equal(t, int32(1), slow.calls.Load())
	require.Equal(t, int32(1), fast.calls.Load())
}

func TestLocalStopAbsoluteExpiryBeforeEntry(t *testing.T) {
	b, req := stoppedBridgeFixture(t)
	b.cfg.Broker.attempts[req.Handle].record.AbsoluteExpiry = b.cfg.Broker.clock.Now().Wall.Add(-time.Second)
	b.BeginLocalStop()
	out, err := b.call(context.Background(), "/exec", req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, out)
}

// Arm the decision clock only after the real guest's successful exit payload
// has been read. The next bridge clock read is after Client.Exec returns its
// buffered success, without adding a production test hook.
type exitDecisionClock struct {
	Clock
	armed            atomic.Bool
	entered, release chan struct{}
	once             sync.Once
}

func (c *exitDecisionClock) Now() executionlease.ClockReading {
	if c.armed.Load() {
		c.once.Do(func() { close(c.entered); <-c.release })
	}
	return c.Clock.Now()
}

type exitDecisionConn struct {
	io.ReadWriteCloser
	clock       *exitDecisionClock
	exitPayload bool
}

func (c *exitDecisionConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if c.exitPayload && n > 0 {
		c.clock.armed.Store(true)
		c.exitPayload = false
	}
	if n == 6 && p[0] == 1 && p[1] == 6 && binary.BigEndian.Uint32(p[2:6]) == 1 {
		c.exitPayload = true
	}
	return n, err
}
func TestLocalStopBufferedSuccessAfterAbsoluteExpiry(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprint("expire=", expire), func(t *testing.T) {
			b, req, _, _ := readyStoppedFixture(t)
			base := b.cfg.Broker.clock.(*fakeClock)
			clock := &exitDecisionClock{Clock: base, entered: make(chan struct{}), release: make(chan struct{})}
			// The fixture has already bound its client, so replace only the captured
			// guest transport through a fresh fixture binding before dispatch.
			entry, _ := b.guests.Load(req.Handle)
			guest := entry.(*guestBinding)
			provider := b.cfg.Broker.cfg.Provider.(*readyGuestProvider)
			wrapped := &exitDecisionConn{ReadWriteCloser: provider.conn, clock: clock}
			// NewClient uses the same authenticated pipe and the original host gates.
			client, err := vmguest.NewClient(wrapped, string(req.Handle), vmguest.Limits{MaxFrame: vmguest.MaxFrame, MaxInputBytes: 256 << 10, MaxOutputBytes: 1024, MaxFileBytes: 1024, MaxFiles: 2}, vmguest.HostGates{
				BeginDispatch: func(ctx context.Context, id string) (bool, error) {
					return b.cfg.Broker.BeginDispatch(ctx, req.Handle, id)
				},
				ReserveOutput: func(ctx context.Context, n int64) error { return b.cfg.Broker.ReserveOutput(ctx, req.Handle, n) },
				ReserveFile:   func(ctx context.Context, n int64) error { return b.cfg.Broker.ReserveFile(ctx, req.Handle, n) },
			})
			require.NoError(t, err)
			guest.client = client
			b.cfg.Broker.clock = clock
			type result struct {
				out BridgeResponse
				err error
			}
			done := make(chan result, 1)
			go func() { out, err := b.call(context.Background(), "/exec", req); done <- result{out, err} }()
			<-clock.entered
			if expire {
				b.BeginLocalStop()
				base.mu.Lock()
				base.n += 2 * time.Hour
				base.mu.Unlock()
			}
			close(clock.release)
			got := <-done
			if expire {
				require.ErrorIs(t, got.err, context.DeadlineExceeded)
				require.Empty(t, got.out)
			} else {
				require.NoError(t, got.err)
				require.Equal(t, "ok", string(got.out.Result.Stdout))
			}
		})
	}
}

// Unlike the buffered-success test, stop and expiry both precede the final
// decision. Internal context cancellation must not bypass absolute expiry.
func TestLocalStopAbsoluteExpiryBeatsFenceCancellation(t *testing.T) {
	b, req, conn, _ := readyStoppedFixture(t)
	conn.delayed.Store(true)
	type result struct {
		out BridgeResponse
		err error
	}
	done := make(chan result, 1)
	go func() { out, err := b.call(context.Background(), "/exec", req); done <- result{out, err} }()
	<-conn.entered
	b.BeginLocalStop()
	clock := b.cfg.Broker.clock.(*fakeClock)
	clock.mu.Lock()
	clock.n += 2 * time.Hour
	clock.mu.Unlock()
	close(conn.release)
	got := <-done
	require.ErrorIs(t, got.err, context.DeadlineExceeded)
	require.Empty(t, got.out)
}
