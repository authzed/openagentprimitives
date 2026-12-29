//go:build e2e

package e2e

// Portable integration fixture: the runtime, TLS bridge, broker, verifier and
// guest protocol are real. Only physical VM ownership is synthetic. Guest
// commands run in a private fixture root and never use a deployment or a model.
import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/controllers/toolcall"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	adapter "github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

const DesktopFixtureImage = "sha256:fc9388ded77e92a136dc872ea4cc70b7422d43117fac2d7f60c333484320a6c3"
const DesktopFixtureManifest = "d0079c5b02660d6ff7e8d6c3bc74585b22f4d2802205e0c86281cd72eba93b38"
const DesktopFixtureHTML = "<!doctype html><title>Invocation artifact</title><p>captured offline</p>"

type fixtureClock struct{ origin time.Time }

func (c fixtureClock) Now() executionlease.ClockReading {
	n := time.Now()
	return executionlease.ClockReading{Wall: n.Round(0), Monotonic: n.Sub(c.origin)}
}

type desktopFixtureWorker struct {
	mu      sync.Mutex
	live    bool
	stopped chan struct{}
	once    sync.Once
	confirm <-chan struct{}
	onBoot  func()
}

func (w *desktopFixtureWorker) Configure(host.Resources) error { return nil }
func (w *desktopFixtureWorker) Start(context.Context) error {
	if w.onBoot != nil {
		w.onBoot()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.stopped:
		return fmt.Errorf("fixture boot fenced")
	default:
	}
	w.live = true
	return nil
}
func (w *desktopFixtureWorker) Stop(context.Context) error { return w.Kill() }
func (w *desktopFixtureWorker) Kill() error {
	w.mu.Lock()
	w.live = false
	w.mu.Unlock()
	w.once.Do(func() { close(w.stopped) })
	return nil
}
func (w *desktopFixtureWorker) Wait() error {
	<-w.stopped
	if w.confirm != nil {
		<-w.confirm
	}
	return nil
}

type DesktopVMFixture struct {
	Broker    *host.Broker
	Bridge    *host.Bridge
	Bootstrap *host.Bootstrap
	Runtime   *adapter.Runtime
	mu        sync.Mutex
	workers   map[host.Handle]*desktopFixtureWorker
	root      string
	clock     fixtureClock
	// Hooks block only synthetic lifecycle boundaries. Set before dispatch.
	Before       func(string)
	Confirm      <-chan struct{}
	cleanupError error
}

func (f *DesktopVMFixture) Open(_ context.Context, s host.WorkerSpec) (host.SupervisorClient, error) {
	w := &desktopFixtureWorker{stopped: make(chan struct{}), confirm: f.Confirm, onBoot: func() { f.boundary("boot") }}
	f.mu.Lock()
	f.workers[s.Ownership.Handle] = w
	f.mu.Unlock()
	return host.NewSupervisor(s, w, f.clock)
}
func (f *DesktopVMFixture) boundary(name string) {
	if f.Before != nil {
		f.Before(name)
	}
}
func (f *DesktopVMFixture) Reap(_ context.Context, o host.Ownership) error {
	f.mu.Lock()
	w := f.workers[o.Handle]
	f.mu.Unlock()
	if w == nil {
		return nil
	}
	return errors.Join(w.Kill(), w.Wait())
}
func (f *DesktopVMFixture) Cleanup(context.Context, host.Ownership) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cleanupError
}
func (f *DesktopVMFixture) SetCleanupError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanupError = err
}
func (f *DesktopVMFixture) Guest(_ context.Context, o host.Ownership) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	w := f.workers[o.Handle]
	f.mu.Unlock()
	if w == nil {
		return nil, fmt.Errorf("fixture ownership absent")
	}
	w.mu.Lock()
	live := w.live
	w.mu.Unlock()
	if !live {
		return nil, fmt.Errorf("fixture VM not live")
	}
	root := filepath.Join(f.root, string(o.Handle))
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	a, b := net.Pipe()
	go func() {
		err := vmguest.Serve(context.Background(), b, vmguest.Limits{Root: root, MaxFrame: vmguest.MaxFrame, MaxInputBytes: 256 << 10, MaxOutputBytes: 2 << 20, MaxFileBytes: 64 << 20, MaxFiles: 256})
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, net.ErrClosed) {
			slog.Info("synthetic fixture guest stopped", "error", err)
		}
	}()
	go func() {
		<-w.stopped
		if err := b.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			slog.Info("fixture guest close", "error", err)
		}
	}()
	return a, nil
}

// ConfigureDesktopVMFixture supplies the same trusted installation and adapter
// dependencies used by operator startup. All keys/disks are temporary fixtures.
func ConfigureDesktopVMFixture(t *testing.T, r *toolcall.Reconciler) *DesktopVMFixture {
	t.Helper()
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := &DesktopVMFixture{root: root, workers: map[host.Handle]*desktopFixtureWorker{}, clock: fixtureClock{time.Now()}}
	b, err := host.OpenBootstrap(filepath.Join(root, "trust"))
	require.NoError(t, err)
	f.Bootstrap = b
	// Reserve an isolated TLS endpoint before publishing trusted Secret data.
	var bridge *host.Bridge
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/grant":
			f.boundary("renewal")
		case "/ensure":
			f.boundary("queue")
		case "/put":
			f.boundary("hydrate")
		case "/exec":
			f.boundary("execute")
		case "/get":
			f.boundary("harvest")
		}
		bridge.ServeHTTP(w, req)
	}))
	require.NoError(t, b.Provision(ctx, r.Client, "default", "https://"+srv.Listener.Addr().String()))
	authority, err := host.NewBridgeAuthority(b.InstallationID(), b.Identity())
	require.NoError(t, err)
	broker, err := host.NewBroker(host.Config{Directory: filepath.Join(root, "broker"), InstallationID: b.InstallationID(), PublicKey: b.PublicKey(), Provider: f, Clock: f.clock, Limits: host.Limits{MaxConcurrent: 1, MaxQueued: 1, MaxRecords: 128, CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30, OutputBytes: 2 << 20, FileBytes: 64 << 20, Files: 256, MaxDuration: 600 * time.Second}})
	require.NoError(t, err)
	f.Broker = broker
	bridge, err = host.NewBridge(host.BridgeConfig{Broker: broker, Authority: authority, Profile: host.Profile{Image: DesktopFixtureImage, ManifestSHA256: DesktopFixtureManifest}})
	require.NoError(t, err)
	f.Bridge = bridge
	srv.TLS = authority.TLSConfig()
	srv.StartTLS()
	rt, err := adapter.RuntimeFromSecret(ctx, r.Client, b.AuthorityKey(), b.TransportKey())
	require.NoError(t, err)
	f.Runtime = rt
	var key corev1.Secret
	require.NoError(t, r.Client.Get(ctx, b.SigningKey(), &key))
	seed, err := hex.DecodeString(string(key.Data["execution-signing-key"]))
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: ed25519.NewKeyFromSeed(seed)}, nil)
	require.NoError(t, err)
	r.ExecutionAuthority = b.AuthorityKey()
	r.ExecutionSigner = signer
	r.APIReader = r.Client
	if r.Runtimes == nil {
		r.Runtimes = sandboxkinds.Runtimes{}
	}
	r.Runtimes[adapter.Name] = rt
	t.Cleanup(func() {
		f.SetCleanupError(nil)
		require.NoError(t, bridge.RevokeInstallation(ctx, "fixture teardown"))
		require.NoError(t, broker.Close())
		srv.Close()
		require.NoError(t, b.Close())
	})
	return f
}

var _ host.Provider = (*DesktopVMFixture)(nil)
