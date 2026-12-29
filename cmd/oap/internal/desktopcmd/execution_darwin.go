//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	executionvz "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"golang.org/x/net/netutil"
	"io"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"

	"golang.org/x/sys/unix"
)

// An isolated cluster needs its own stable DHCP identity as well as its own disk.
func isolatedExecutionMAC(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("isolated support directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "cluster-mac")
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 32 {
			return "", fmt.Errorf("unsafe isolated MAC file")
		}
		file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(io.LimitReader(file, 33))
		err = errors.Join(err, file.Close())
		if err != nil {
			return "", err
		}
		mac, err := net.ParseMAC(strings.TrimSpace(string(data)))
		if err != nil || len(mac) != 6 || mac[0]&3 != 2 {
			return "", fmt.Errorf("invalid isolated MAC")
		}
		return mac.String(), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	mac := make(net.HardwareAddr, 6)
	if _, err := rand.Read(mac); err != nil {
		return "", err
	}
	mac[0] = (mac[0] & 0xfc) | 2
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(mac.String() + "\n")
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return "", err
	}
	d, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	if err = errors.Join(d.Sync(), d.Close()); err != nil {
		return "", err
	}
	return mac.String(), nil
}

func verifyExecutionFile(path, digest string, size int64) (result error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || (size > 0 && st.Size() != size) {
		return fmt.Errorf("execution artifact size/type mismatch: %s", filepath.Base(path))
	}
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("execution artifact digest mismatch: %s", filepath.Base(path))
	}
	return nil
}

// The bundled catalog is trusted host installation input, never caller input.
// Existing installations pin its exact digest before opening admissions.
func parseExecutionCatalog(data []byte) (host.Profile, string, error) {
	return parseExecutionCatalogWithPolicy(data, nil)
}
func parseExecutionCatalogWithPolicy(data, policy []byte) (host.Profile, string, error) {
	var manifest host.PreparedCatalog
	var err error
	if len(policy) == 0 {
		manifest, err = host.ParsePreparedCatalog(data)
	} else {
		manifest, err = host.ParsePreparedCatalogWithPolicy(data, policy)
	}
	if err != nil {
		return host.Profile{}, "", err
	}
	sum := sha256.Sum256(data)
	profile := host.Profile{Image: "sha256:" + manifest.SHA256, ManifestSHA256: hex.EncodeToString(sum[:]), Resources: host.Resources{CPUs: manifest.Profile.CPUs, MemoryBytes: manifest.Profile.MemoryBytes, DiskBytes: manifest.Profile.DiskBytes}, MaxDuration: time.Duration(manifest.Profile.MaxDurationSeconds) * time.Second}
	if manifest.Schema == 2 {
		profile.Name = "offline-prepared-v1"
	} else {
		profile.Name = "offline-kind-v1"
	}
	return profile, manifest.WorkerSHA256, nil
}
func loadExecutionCatalog(dir string) (host.Profile, error) {
	f, err := os.OpenFile(filepath.Join(dir, "execution.manifest.json"), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return host.Profile{}, err
	}
	st, err := f.Stat()
	if err != nil {
		return host.Profile{}, errors.Join(err, f.Close())
	}
	if !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return host.Profile{}, errors.Join(fmt.Errorf("invalid bounded execution manifest"), f.Close())
	}
	data, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	err = errors.Join(err, f.Close())
	if err != nil {
		return host.Profile{}, err
	}
	var header struct {
		Schema int `json:"schema"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return host.Profile{}, err
	}
	var policy []byte
	if header.Schema == 2 {
		policyFile, openErr := os.OpenFile(filepath.Join(dir, "execution.policy.json"), os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			return host.Profile{}, openErr
		}
		policyStat, statErr := policyFile.Stat()
		if statErr != nil || !policyStat.Mode().IsRegular() || policyStat.Size() > 64<<10 {
			_ = policyFile.Close()
			return host.Profile{}, fmt.Errorf("invalid bounded execution policy")
		}
		policy, err = io.ReadAll(io.LimitReader(policyFile, 64<<10+1))
		err = errors.Join(err, policyFile.Close())
		if err != nil || len(policy) > 64<<10 {
			return host.Profile{}, fmt.Errorf("invalid bounded execution policy: %w", err)
		}
	}
	profile, workerHash, err := parseExecutionCatalogWithPolicy(data, policy)
	if err != nil {
		return host.Profile{}, err
	}
	if err = verifyExecutionFile(filepath.Join(dir, "execution.raw"), strings.TrimPrefix(profile.Image, "sha256:"), profile.Resources.DiskBytes); err != nil {
		return host.Profile{}, err
	}
	if err = verifyExecutionFile(filepath.Join(dir, "apvmworker"), workerHash, 0); err != nil {
		return host.Profile{}, err
	}
	if err = exec.Command("/usr/bin/codesign", "--verify", "--strict", filepath.Join(dir, "apvmworker")).Run(); err != nil {
		return host.Profile{}, fmt.Errorf("execution worker signature verification: %w", err)
	}
	return profile, nil
}
func verifyExecutionResources(dir string) error { _, err := loadExecutionCatalog(dir); return err }

func executionHostLimits() host.Limits {
	return host.Limits{MaxConcurrent: 1, MaxQueued: 1, MaxRecords: 4096, CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30, OutputBytes: 2 << 20, FileBytes: 64 << 20, Files: 256, MaxDuration: 600 * time.Second}
}
func executionHostLimitsForProfile(profile host.Profile) host.Limits {
	limits := executionHostLimits()
	limits.CPUs = profile.Resources.CPUs
	limits.MemoryBytes = profile.Resources.MemoryBytes
	limits.DiskBytes = profile.Resources.DiskBytes
	limits.MaxDuration = profile.MaxDuration
	return limits
}

type executionCluster interface {
	GuestIP(context.Context) (string, error)
	ExecutionListener() (net.Listener, error)
	ExecutionRelay(context.Context, bool) error
}

type executionBinding struct {
	bridge    *host.Bridge
	authority *host.BridgeAuthority
}
type executionHost struct {
	profile                 host.Profile
	mu                      sync.Mutex
	trust                   *host.Bootstrap
	broker                  *host.Broker
	config                  host.Config
	reader                  client.Client
	current                 atomic.Pointer[executionBinding]
	cancel                  context.CancelFunc
	server, admin           *http.Server
	listener, adminListener net.Listener
	logf                    func(string, ...any)
	closed                  bool
	closing                 bool
	startupFailed           bool
	startedDisabled         bool
	closeErr                error
	relayIP                 string
	relayPolicy             *networkingv1.NetworkPolicy
	relayPolicyPending      *networkingv1.NetworkPolicy
}

func (e *executionHost) bind() error {
	if err := e.loadRelayPolicyIntent(); err != nil {
		return err
	}
	broker, err := host.NewBroker(e.config)
	if err != nil {
		return err
	}
	auth, err := host.NewBridgeAuthority(e.trust.InstallationID(), e.trust.Identity())
	if err != nil {
		return errors.Join(err, broker.Close())
	}
	bridge, err := host.NewBridge(host.BridgeConfig{Broker: broker, Authority: auth, Profile: e.profile})
	if err != nil {
		return errors.Join(err, broker.Close())
	}
	e.startedDisabled = e.trust.Disabled()
	if e.startedDisabled {
		bridge.FenceInstallation()
	}
	e.broker = broker
	e.current.Store(&executionBinding{bridge, auth})
	return nil
}
func (e *executionHost) stop(ctx context.Context) error {
	return errors.Join(e.trust.Stop(ctx, e.current.Load().bridge), e.removeRelayPolicy(ctx))
}
func (e *executionHost) adminAction(ctx context.Context, reset bool) error {
	binding := e.current.Load()
	binding.bridge.FenceInstallation()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || (e.closing && reset) {
		return fmt.Errorf("execution host shutting down; retry stop to reconcile cleanup")
	}
	if binding != e.current.Load() {
		return fmt.Errorf("execution epoch retired")
	}
	if reset {
		drainCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		drainErr := binding.bridge.Retire(drainCtx)
		cancel()
		if drainErr != nil {
			return errors.Join(drainErr, e.trust.Disable())
		}
	}
	if err := e.stop(ctx); err != nil {
		return err
	}
	if !reset {
		return nil
	}
	// Stop verified every domain Gone and cleaned. Close releases the journal
	// lock; the new broker reloads tombstones and never adopts an old supervisor.
	if err := e.broker.Close(); err != nil {
		return err
	}
	if err := e.trust.RotateEndpoint(ctx, e.reader, "https://"+net.JoinHostPort(e.relayIP, "5053")); err != nil {
		return err
	}
	if err := e.bind(); err != nil {
		return errors.Join(err, e.trust.Disable())
	}
	if err := e.configureOperator(ctx); err != nil {
		return errors.Join(err, e.stop(ctx))
	}
	return nil
}
func (e *executionHost) configureOperator(ctx context.Context) error {
	if err := e.ensureRelayPolicy(ctx); err != nil {
		return err
	}
	key := client.ObjectKey{Namespace: cloud.WebdServiceNamespace, Name: cloud.OperatorDeploymentName}
	var deployment appsv1.Deployment
	if err := e.reader.Get(ctx, key, &deployment); err != nil {
		return err
	}
	authority, transport, signing := e.trust.AuthorityKey(), e.trust.TransportKey(), e.trust.SigningKey()
	env := map[string]string{"AP_EXECUTION_AUTHORITY": authority.Namespace + "/" + authority.Name, "AP_EXECUTION_SIGNING_SECRET": signing.Name, "AP_DESKTOP_EXECUTION_BRIDGE_SECRET": transport.Namespace + "/" + transport.Name}
	found := false
	for i := range deployment.Spec.Template.Spec.Containers {
		container := &deployment.Spec.Template.Spec.Containers[i]
		if container.Name != "operator" {
			continue
		}
		found = true
		for name, value := range env {
			present := false
			for j := range container.Env {
				if container.Env[j].Name == name {
					container.Env[j] = corev1.EnvVar{Name: name, Value: value}
					present = true
					break
				}
			}
			if !present {
				container.Env = append(container.Env, corev1.EnvVar{Name: name, Value: value})
			}
		}
	}
	if !found {
		return fmt.Errorf("operator container unavailable for Desktop execution configuration")
	}
	if deployment.Spec.Template.Annotations == nil {
		deployment.Spec.Template.Annotations = map[string]string{}
	}
	sum := sha256.Sum256(e.trust.Identity().ClientCertificate)
	deployment.Spec.Template.Annotations["oap.authzed.com/desktop-execution-transport"] = hex.EncodeToString(sum[:])
	return e.reader.Update(ctx, &deployment)
}
func (e *executionHost) close(ctx context.Context) error {
	binding := e.current.Load()
	binding.bridge.FenceInstallation()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return e.closeErr
	}
	if binding != e.current.Load() {
		return fmt.Errorf("execution epoch retired; retry shutdown")
	}
	e.closing = true
	e.cancel()
	drainCtx, drainCancel := context.WithTimeout(ctx, 5*time.Second)
	drainErr := binding.bridge.Retire(drainCtx)
	drainCancel()
	if drainErr != nil {
		e.closeErr = errors.Join(drainErr, e.trust.Disable())
		return e.closeErr
	}
	// Normal Desktop shutdown revokes attempts without permanently disabling
	// healthy installation trust. Emergency stop and failed fresh checks latch it.
	revokeErr := e.current.Load().bridge.RevokeInstallation(ctx, "Desktop shutdown")
	cleanupErr := e.current.Load().bridge.CleanupAll(ctx)
	var latchErr error
	if e.startupFailed {
		latchErr = e.trust.Disable()
	}
	e.closeErr = errors.Join(revokeErr, cleanupErr, latchErr, e.removeRelayPolicy(ctx))
	if e.closeErr != nil {
		// Keep ownership locks, journal and local administration available. A
		// later stop retries reconciliation; unknown domains still gate teardown.
		return e.closeErr
	}
	e.closed = true
	var serverErr, adminErr error
	if e.server != nil {
		serverErr = e.server.Close()
	}
	if e.admin != nil {
		adminErr = e.admin.Close()
	}
	// A failure before Serve still owns its listeners; Server.Close alone does
	// not know about those. Already-closed listeners are successful cleanup.
	closeListener := func(l net.Listener) error {
		if l == nil {
			return nil
		}
		err := l.Close()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	}
	e.closeErr = errors.Join(serverErr, adminErr, closeListener(e.listener), closeListener(e.adminListener), e.broker.Close(), e.trust.Close())
	return e.closeErr
}

// canceledListener returns immediately on Close even though the VZ library does
// not unblock its native Accept. At most one dormant native accept remains until
// process exit. Reset reuses this listener and cannot accumulate native accepts.
type canceledListener struct {
	net.Listener
	once sync.Once
	done chan struct{}
}

func (l *canceledListener) Close() error {
	var err error
	l.once.Do(func() { close(l.done); err = l.Listener.Close() })
	return err
}
func (l *canceledListener) Accept() (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result)
	go func() {
		c, err := l.Listener.Accept()
		select {
		case ch <- result{c, err}:
		case <-l.done:
			if c != nil {
				if err := c.Close(); err != nil {
					slog.Error("close late execution connection", "error", err)
				}
			}
		}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

type executionTLSListener struct {
	net.Listener
	host *executionHost
}
type trackedExecutionConn struct {
	net.Conn
	authority *host.BridgeAuthority
	once      sync.Once
	err       error
}

func (c *trackedExecutionConn) Close() error {
	c.once.Do(func() { c.authority.Untrack(c); c.err = c.Conn.Close() })
	return c.err
}
func (l *executionTLSListener) Accept() (net.Conn, error) {
	for {
		raw, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		binding := l.host.current.Load()
		tracked := &trackedExecutionConn{Conn: raw, authority: binding.authority}
		if err = binding.authority.Track(tracked); err != nil {
			if closeErr := tracked.Close(); closeErr != nil {
				return nil, closeErr
			}
			continue
		}
		return tls.Server(tracked, binding.authority.TLSConfig()), nil
	}
}

func (s *desktopState) startExecution(ctx context.Context) error {
	s.executionMu.Lock()
	defer s.executionMu.Unlock()
	if !s.executionEnabled {
		return nil
	}
	if s.execution != nil {
		s.execution.mu.Lock()
		closing := s.execution.closing
		s.execution.mu.Unlock()
		if closing {
			return fmt.Errorf("execution startup cleanup unresolved; stop/reconcile before restart")
		}
		return nil
	}
	directory := filepath.Join(s.resources, "execution")
	profile, err := loadExecutionCatalog(directory)
	if err != nil {
		return err
	}
	trust, err := host.OpenBootstrap(filepath.Join(s.support, "execution-trust"))
	if err != nil {
		return err
	}
	kc, err := kube.New(kube.ClientOpts{Kubeconfig: filepath.Join(s.support, kubeconfigFileName)})
	if err != nil {
		return errors.Join(err, trust.Close())
	}
	ip, err := s.executionProvider.GuestIP(ctx)
	if err != nil {
		return errors.Join(err, trust.Close())
	}
	executionClient, err := executionStartupClient(ctx, kc, trust.Initialized())
	if err != nil {
		return errors.Join(err, trust.Close())
	}
	if !trust.Initialized() {
		if err = trust.Provision(ctx, executionClient, cloud.WebdServiceNamespace, "https://"+net.JoinHostPort(ip, "5053")); err != nil {
			return errors.Join(err, trust.Close())
		}
	}
	catalog, err := json.Marshal(struct {
		Manifest string
		Limits   host.Limits
	}{profile.ManifestSHA256, executionHostLimitsForProfile(profile)})
	if err != nil {
		return errors.Join(err, trust.Close())
	}
	if err = trust.BindCatalog(string(catalog)); err != nil {
		return errors.Join(err, trust.Close())
	}
	provider, err := executionvz.New(executionvz.Config{WorkerPath: filepath.Join(directory, "apvmworker"), Image: executionvz.Image{Path: filepath.Join(directory, "execution.raw"), SHA256: strings.TrimPrefix(profile.Image, "sha256:")}, VsockPort: 5052})
	if err != nil {
		return errors.Join(err, trust.Close())
	}
	runCtx, cancel := context.WithCancel(s.ctx)
	e := &executionHost{relayIP: ip, profile: profile, trust: trust, reader: executionClient, cancel: cancel, logf: s.logf, config: host.Config{Directory: filepath.Join(s.support, "execution-journal"), InstallationID: trust.InstallationID(), PublicKey: trust.PublicKey(), Limits: executionHostLimitsForProfile(profile), Provider: provider}}
	if err = e.bind(); err != nil {
		cancel()
		return errors.Join(err, trust.Close())
	}
	return s.startBoundExecution(ctx, runCtx, e)
}

// startBoundExecution owns every post-bind failure, including ambiguous API
// writes. Publication precedes startup so normal stop can retry retained cleanup.
func (s *desktopState) startBoundExecution(ctx, runCtx context.Context, e *executionHost) (resultErr error) {
	var err error
	started := false
	s.execution = e
	defer func() {
		if started {
			return
		}
		// Block reset immediately; close persists the startup-failure latch and
		// retains its lock for retry if that persistence or cleanup is uncertain.
		e.mu.Lock()
		e.startupFailed = true
		e.closing = true
		e.mu.Unlock()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cleanupErr := e.close(cleanupCtx)
		resultErr = errors.Join(resultErr, cleanupErr)
		if cleanupErr == nil {
			s.execution = nil
		}
	}()
	// A prior process may have died around an API write. Revoke admission and
	// reconcile the durable intent before any reset can publish another grant.
	// Retain the admin route even if that cleanup remains unresolved.
	var recoveryErr error
	if e.relayPolicy != nil || e.relayPolicyPending != nil {
		recoveryErr = e.stop(ctx)
	}
	// Fresh bootstrap authority reads precede listener exposure. A disabled
	// installation remains administrable locally but cannot serve executions.
	checkCtx, checkCancel := context.WithTimeout(ctx, 2*time.Second)
	checkErr := e.trust.Check(checkCtx, e.reader)
	checkCancel()
	if checkErr != nil {
		if stopErr := e.stop(ctx); stopErr != nil {
			s.logf("execution containment: %v", stopErr)
		}
		s.logf("execution admission closed: %v", checkErr)
	}
	listener, err := s.executionProvider.ExecutionListener()
	if err != nil {
		return err
	}
	e.listener = &executionTLSListener{Listener: netutil.LimitListener(&canceledListener{Listener: listener, done: make(chan struct{})}, 16), host: e}
	writeTimeout := max(610*time.Second, e.profile.MaxDuration+10*time.Second)
	e.server = &http.Server{ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 610 * time.Second, WriteTimeout: writeTimeout, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.current.Load().bridge.ServeHTTP(w, r) })}
	e.adminListener, err = openExecutionAdminListener(s.support)
	if err != nil {
		return err
	}
	e.admin = &http.Server{ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 4096, Handler: e.adminHandler()}

	go func() {
		if err := e.server.Serve(e.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("execution bridge stopped: %v", err)
			if err := e.adminAction(context.Background(), false); err != nil {
				s.logf("execution stop: %v", err)
			}
		}
	}()
	go func() {
		if err := e.admin.Serve(netutil.LimitListener(e.adminListener, 4)); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("execution admin server stopped: %v", err)
			if stopErr := e.adminAction(context.Background(), false); stopErr != nil {
				s.logf("execution stop: %v", stopErr)
			}
		}
	}()
	if recoveryErr != nil {
		return recoveryErr
	}
	if err = s.executionProvider.ExecutionRelay(ctx, true); err != nil {
		return err
	}
	if !e.trust.Disabled() {
		if err = e.configureOperator(ctx); err != nil {
			return err
		}
	}
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := e.checkTrust(runCtx); err != nil {
					s.logf("execution trust/containment: %v", err)
				}
			}
		}
	}()
	started = true
	s.execution = e
	return nil
}
func (s *desktopState) stopExecution(ctx context.Context) error {
	s.executionMu.Lock()
	defer s.executionMu.Unlock()
	if s.execution == nil {
		return nil
	}
	closeErr := s.execution.close(ctx)
	relayErr := s.executionProvider.ExecutionRelay(ctx, false)
	if closeErr != nil {
		return errors.Join(closeErr, relayErr)
	}
	if relayErr != nil {
		return &executionRelayStopError{relayErr}
	}
	s.execution = nil
	return nil
}

// checkTrust and reset share the lifecycle mutex. A poll started against the old
// epoch must finish containment before reset can publish a replacement. No old
// asynchronous callback can disable the newly rotated epoch.
func (e *executionHost) checkTrust(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.closing || (e.trust.Disabled() && !e.current.Load().bridge.CleanupOnly()) || ctx.Err() != nil {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	var err error
	if e.current.Load().bridge.CleanupOnly() {
		err = errors.Join(e.trust.CheckPinned(readCtx, e.reader), e.validateRelayPolicy(readCtx))
	} else {
		err = e.trust.Check(readCtx, e.reader)
	}
	cancel()
	if err == nil {
		return nil
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopCancel()
	if ctx.Err() != nil {
		// Normal Desktop shutdown still revokes physical execution, but must not
		// persist an emergency disable merely because its observer was canceled.
		return errors.Join(err, e.current.Load().bridge.RevokeInstallation(stopCtx, "Desktop shutdown"))
	}
	return errors.Join(err, e.stop(stopCtx))
}

func resolveIsolatedSupport(requested, defaultDir string) (string, error) {
	if filepath.Clean(requested) == filepath.Clean(defaultDir) {
		return "", fmt.Errorf("isolated --support-dir must differ from the persistent Desktop directory")
	}
	if err := os.MkdirAll(requested, 0700); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return "", err
	}
	existing, err := filepath.EvalSymlinks(defaultDir)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if resolved == existing || resolved == filepath.Clean(defaultDir) {
		return "", fmt.Errorf("isolated --support-dir must differ from the persistent Desktop directory")
	}
	return resolved, nil
}

func (e *executionHost) adminHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != "/stop" && r.URL.Path != "/reset") {
			http.Error(w, "unknown local admin operation", http.StatusBadRequest)
			return
		}
		var err error
		if r.URL.Path == "/stop" {
			err = e.localAdminStop(r.Context())
		} else {
			err = e.adminAction(r.Context(), true)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if _, err := fmt.Fprint(w, "execution "+r.URL.Path[1:]+" complete"); err != nil {
			e.logf("execution admin response closed: %v", err)
		}
	})
}

// Caller holds the exclusive execution trust directory lock before replacing
// a stale socket. Non-socket paths are never removed.
func openExecutionAdminListener(support string) (net.Listener, error) {
	path := filepath.Join(support, "execution-admin.sock")
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("unsafe execution admin socket path")
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	return listener, nil
}

// Only the local admin /stop route can establish cleanup-only in this epoch.
// Internal failures continue to call stop/adminAction and fully revoke transport.
func (e *executionHost) localAdminStop(ctx context.Context) error {
	binding := e.current.Load()
	binding.bridge.BeginLocalStop() // Never wait for lifecycle, journal, or API IO.
	e.mu.Lock()
	defer e.mu.Unlock()
	if binding != e.current.Load() || e.closed {
		return fmt.Errorf("execution epoch retired or shutting down")
	}
	if e.closing {
		// Shutdown cleanup failures remain retryable through local administration,
		// but can never establish cleanup-only permission in the retiring epoch.
		return e.stop(ctx)
	}
	persistErr := e.trust.Disable()
	if persistErr != nil {
		// Failed initial save cannot promise crash-durable disable. Retain ownership.
		return errors.Join(persistErr, binding.bridge.RevokeInstallation(ctx, "local stop persistence failed"), binding.bridge.CleanupAll(ctx))
	}
	// A restart of a disabled installation has no cleanup-only epoch to retain.
	// Reconcile owned guests and policy through the full stop path, including
	// when an earlier stop already removed the policy and its intent record.
	if e.startedDisabled {
		return e.stop(ctx)
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	validationErr := errors.Join(e.trust.CheckPinned(readCtx, e.reader), e.validateRelayPolicy(readCtx))
	cancel()
	if validationErr != nil {
		return errors.Join(validationErr, e.stop(ctx))
	}
	containmentErr := binding.bridge.CompleteLocalStop(ctx)
	if containmentErr != nil {
		return errors.Join(containmentErr, e.stop(ctx))
	}
	return binding.bridge.PublishCleanupOnly()
}
