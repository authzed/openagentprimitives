//go:build darwin && arm64

package desktopcmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"io"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsolatedDesktopMACStableAndDistinct(t *testing.T) {
	firstDir, secondDir := t.TempDir(), t.TempDir()
	first, err := isolatedExecutionMAC(firstDir)
	require.NoError(t, err)
	again, err := isolatedExecutionMAC(firstDir)
	require.NoError(t, err)
	require.Equal(t, first, again)
	second, err := isolatedExecutionMAC(secondDir)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	mac, err := net.ParseMAC(first)
	require.NoError(t, err)
	require.Equal(t, byte(2), mac[0]&3)
}

func TestExecutionOptInRequiresIsolatedSupport(t *testing.T) {
	require.NoError(t, validateDesktopOptions(desktopOptions{}))
	require.Error(t, validateDesktopOptions(desktopOptions{Execution: true}))
	require.Error(t, validateDesktopOptions(desktopOptions{Execution: true, Support: "relative"}))
	require.NoError(t, validateDesktopOptions(desktopOptions{Execution: true, Support: t.TempDir()}))
}

func TestExecutionFilesRejectMismatchAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture")
	require.NoError(t, os.WriteFile(path, []byte("abc"), 0600))
	require.NoError(t, verifyExecutionFile(path, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", 3))
	require.Error(t, verifyExecutionFile(path, strings.Repeat("a", 64), 3))
	require.Error(t, verifyExecutionFile(path, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", 4))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(path, link))
	require.Error(t, verifyExecutionFile(link, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", 3))
}

type adminFixtureProvider struct{ cleanupErr error }

func (p *adminFixtureProvider) Open(context.Context, host.WorkerSpec) (host.SupervisorClient, error) {
	return nil, fmt.Errorf("fixture never boots")
}
func (p *adminFixtureProvider) Reap(context.Context, host.Ownership) error    { return nil }
func (p *adminFixtureProvider) Cleanup(context.Context, host.Ownership) error { return p.cleanupErr }

type adminFixtureAPI struct{ client.Client }

func (c *adminFixtureAPI) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	o.SetUID(types.UID("uid-" + o.GetName()))
	o.SetGeneration(1)
	return c.Client.Create(ctx, o, opts...)
}
func newAdminFixture(t *testing.T) (*executionHost, *adminFixtureProvider, host.Handle) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: cloud.OperatorDeploymentName, Namespace: cloud.WebdServiceNamespace}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "operator"}}}}}}
	c := &adminFixtureAPI{fake.NewClientBuilder().WithScheme(scheme).WithObjects(deployment).Build()}
	fixtureDir := t.TempDir()
	trust, err := host.OpenBootstrap(filepath.Join(fixtureDir, "trust"))
	require.NoError(t, err)
	require.NoError(t, trust.Provision(context.Background(), c, cloud.WebdServiceNamespace, "https://192.168.64.12:5053"))
	provider := &adminFixtureProvider{}
	e := &executionHost{relayIP: "192.168.64.12", profile: host.Profile{Image: "sha256:" + strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("a", 64)}, trust: trust, reader: c, config: host.Config{Directory: filepath.Join(fixtureDir, "journal"), InstallationID: trust.InstallationID(), PublicKey: trust.PublicKey(), Provider: provider, Limits: executionHostLimits()}}
	require.NoError(t, e.bind())
	h, err := e.broker.Recover(context.Background(), executionlease.Scope{InstallationID: trust.InstallationID(), OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"})
	require.NoError(t, err)
	t.Cleanup(func() {
		provider.cleanupErr = nil
		require.NoError(t, e.broker.Close())
		require.NoError(t, trust.Close())
	})
	return e, provider, h
}
func TestExecutionResetRetainsTombstonesAndRotatesTransport(t *testing.T) {
	e, _, h := newAdminFixture(t)
	old := e.current.Load()
	cert := append([]byte(nil), e.trust.Identity().ClientCertificate...)
	require.NoError(t, e.adminAction(context.Background(), true))
	require.NotEqual(t, old, e.current.Load())
	require.NotEqual(t, cert, e.trust.Identity().ClientCertificate)
	state, err := e.broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, host.Gone, state.Phase)
	require.True(t, state.Revoked)
	require.False(t, state.CleanedAt.IsZero())
	var deployment appsv1.Deployment
	require.NoError(t, e.reader.Get(context.Background(), client.ObjectKey{Namespace: cloud.WebdServiceNamespace, Name: cloud.OperatorDeploymentName}, &deployment))
	require.NotEmpty(t, deployment.Spec.Template.Annotations["oap.authzed.com/desktop-execution-transport"])
}
func TestExecutionResetRetargetsPrivateGuestAddress(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	e.relayIP = "192.168.64.13" // The owned control VM received a new DHCP lease.
	require.NoError(t, e.adminAction(context.Background(), true))
	var transport corev1.Secret
	require.NoError(t, e.reader.Get(context.Background(), e.trust.TransportKey(), &transport))
	require.Equal(t, "https://192.168.64.13:5053", string(transport.Data["endpoint"]))
	var policy networkingv1.NetworkPolicy
	require.NoError(t, e.reader.Get(context.Background(), client.ObjectKey{Namespace: cloud.WebdServiceNamespace, Name: e.trust.AuthorityKey().Name + "-relay"}, &policy))
	require.Equal(t, "192.168.64.13/32", policy.Spec.Egress[0].To[0].IPBlock.CIDR)
	require.False(t, e.trust.Disabled())
}
func TestExecutionResetRefusesUncertainCleanup(t *testing.T) {
	e, p, h := newAdminFixture(t)
	cert := append([]byte(nil), e.trust.Identity().ClientCertificate...)
	p.cleanupErr = errors.New("cleanup uncertain")
	require.Error(t, e.adminAction(context.Background(), true))
	require.True(t, e.trust.Disabled())
	require.Equal(t, cert, e.trust.Identity().ClientCertificate)
	state, err := e.broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, host.CleanupPending, state.Phase)
	require.True(t, state.CleanedAt.IsZero())
}

type blockedAdminRead struct {
	client.Client
	entered, release chan struct{}
	once             sync.Once
}

func (c *blockedAdminRead) Get(ctx context.Context, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	blocked := false
	c.once.Do(func() { blocked = true; close(c.entered); <-c.release })
	if blocked {
		return context.Canceled
	}
	return c.Client.Get(ctx, k, o, opts...)
}
func TestResetQuiescesOldPollBeforePublishingNewEpoch(t *testing.T) {
	e, _, h := newAdminFixture(t)
	c := &blockedAdminRead{Client: e.reader, entered: make(chan struct{}), release: make(chan struct{})}
	e.reader = c
	poll := make(chan error, 1)
	go func() { poll <- e.checkTrust(context.Background()) }()
	<-c.entered
	reset := make(chan error, 1)
	go func() { reset <- e.adminAction(context.Background(), true) }()
	close(c.release)
	require.ErrorIs(t, <-poll, context.Canceled)
	require.NoError(t, <-reset)
	require.False(t, e.trust.Disabled())
	require.NoError(t, e.checkTrust(context.Background()))
	state, err := e.broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, host.Gone, state.Phase)
}

type fixtureExecutionListener struct {
	connections chan net.Conn
	done        chan struct{}
	once        sync.Once
}

func (l *fixtureExecutionListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.connections:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *fixtureExecutionListener) Close() error { l.once.Do(func() { close(l.done) }); return nil }
func (l *fixtureExecutionListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "fixture", Net: "unix"}
}
func TestExecutionListenerTracksBeforeTLSAndRevokesOpenStream(t *testing.T) {
	identity, err := host.NewBridgeIdentity()
	require.NoError(t, err)
	authority, err := host.NewBridgeAuthority("fixture", identity)
	require.NoError(t, err)
	e := &executionHost{}
	e.current.Store(&executionBinding{authority: authority})
	base := &fixtureExecutionListener{connections: make(chan net.Conn, 1), done: make(chan struct{})}
	listener := &executionTLSListener{Listener: base, host: e}
	defer listener.Close()
	server, clientConn := net.Pipe()
	base.connections <- server
	accepted, err := listener.Accept()
	require.NoError(t, err)
	defer accepted.Close()
	tlsCfg, err := identity.ClientTLSConfig()
	require.NoError(t, err)
	tlsClient := tls.Client(clientConn, tlsCfg)
	defer tlsClient.Close()
	require.NoError(t, tlsClient.SetDeadline(time.Now().Add(2*time.Second)))
	handshake := make(chan error, 1)
	go func() { handshake <- accepted.(*tls.Conn).Handshake() }()
	require.NoError(t, tlsClient.Handshake())
	require.NoError(t, <-handshake)
	require.NoError(t, authority.Revoke())
	_, err = tlsClient.Read(make([]byte, 1))
	require.Error(t, err)
}

func TestDefaultDesktopDoesNotInitializeExecution(t *testing.T) {
	dir := t.TempDir()
	s := &desktopState{support: dir}
	require.NoError(t, s.startExecution(context.Background()))
	require.NoError(t, s.stopExecution(context.Background()))
	require.Nil(t, s.execution)
	_, err := os.Stat(filepath.Join(dir, "execution-trust"))
	require.True(t, os.IsNotExist(err))
}

func TestIsolatedSupportRejectsAliasOfPersistentDesktop(t *testing.T) {
	parent := t.TempDir()
	persistent := filepath.Join(parent, "persistent")
	require.NoError(t, os.Mkdir(persistent, 0700))
	alias := filepath.Join(parent, "alias")
	require.NoError(t, os.Symlink(persistent, alias))
	_, err := resolveIsolatedSupport(alias, persistent)
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(persistent, "cluster-mac"))
	require.True(t, os.IsNotExist(err))
}

// This read-only acceptance check is opt-in because the accepted immutable disk
// is 12GiB. It never constructs a provider, launches a VM or touches cluster state.
func TestExecutionAcceptedResources(t *testing.T) {
	directory := os.Getenv("OAP_DESKTOP_VM_TEST_EXECUTION_RESOURCES")
	if directory == "" {
		t.Skip("accepted artifact verification requires OAP_DESKTOP_VM_TEST_EXECUTION_RESOURCES")
	}
	require.NoError(t, verifyExecutionResources(directory))
}

func TestPrivateUnixAdminCommandsStopAndReset(t *testing.T) {
	e, _, h := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	e.logf = t.Logf
	dir, err := os.MkdirTemp("/private/tmp", "oap-desktop-vm-admin-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	listener, err := openExecutionAdminListener(dir)
	require.NoError(t, err)
	server := &http.Server{Handler: e.adminHandler()}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	st, err := os.Stat(filepath.Join(dir, "execution-admin.sock"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), st.Mode().Perm())
	var output bytes.Buffer
	require.NoError(t, executionAdmin(context.Background(), &output, dir, "stop"))
	require.True(t, e.trust.Disabled())
	state, err := e.broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, host.Gone, state.Phase)
	require.NoError(t, executionAdmin(context.Background(), &output, dir, "reset"))
	require.False(t, e.trust.Disabled())
	require.Error(t, executionAdmin(context.Background(), &output, dir, "unknown"))
}

func TestHostCatalogRejectsChangedProfileAndBindsManifestBytes(t *testing.T) {
	valid, readErr := os.ReadFile("../../../../pkg/platform/desktopvm/testdata/catalog.json")
	require.NoError(t, readErr)

	profile, worker, err := parseExecutionCatalog(valid)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("b", 64), worker)
	changed := bytes.Replace(valid, []byte(`"cpus": 2`), []byte(`"cpus": 3`), 1)
	_, _, err = parseExecutionCatalog(changed)
	require.Error(t, err)
	changed = bytes.Replace(valid, []byte(`"maxBufferedFileBytes": 67108864`), []byte(`"maxBufferedFileBytes": 134217728`), 1)
	_, _, err = parseExecutionCatalog(changed)
	require.Error(t, err)
	another, _, err := parseExecutionCatalog(append(valid, '\n'))
	require.NoError(t, err)
	require.NotEqual(t, profile.ManifestSHA256, another.ManifestSHA256, "persisted catalog binds the exact host-approved bytes")
}

func TestDesktopShutdownPollDoesNotPersistEmergencyDisable(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	c := &blockedAdminRead{Client: e.reader, entered: make(chan struct{}), release: make(chan struct{})}
	e.reader = c
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.checkTrust(ctx) }()
	<-c.entered
	cancel()
	close(c.release)
	<-done
	require.NoError(t, e.trust.Close())
	reopened, err := host.OpenBootstrap(filepath.Join(filepath.Dir(e.config.Directory), "trust"))
	require.NoError(t, err)
	defer reopened.Close()
	require.False(t, reopened.Disabled(), "normal Desktop shutdown cancellation is not an emergency disable")
}

type lifecycleFixtureCluster struct{ stops int }

func (p *lifecycleFixtureCluster) ExecutionListener() (net.Listener, error) {
	return nil, errors.New("fixture never listens")
}
func (p *lifecycleFixtureCluster) ExecutionRelay(_ context.Context, start bool) error {
	if start {
		return errors.New("fixture never starts")
	}
	p.stops++
	return nil
}
func TestRepeatedDesktopStopRetainsUnresolvedCleanup(t *testing.T) {
	e, p, h := newAdminFixture(t)
	e.cancel = func() {}
	e.server = &http.Server{}
	e.admin = &http.Server{}
	cluster := &lifecycleFixtureCluster{}
	s := &desktopState{execution: e, executionProvider: cluster}
	p.cleanupErr = errors.New("owned domain cleanup remains uncertain")
	for i := 0; i < 2; i++ {
		err := s.stopExecution(context.Background())
		require.ErrorContains(t, err, "owned domain cleanup remains uncertain", "request %d must block cluster destruction", i+1)
	}
	require.True(t, e == s.execution, "retain local reconciliation route")
	require.Error(t, e.adminAction(context.Background(), true), "shutdown cannot reset/reopen admission")
	p.cleanupErr = nil
	require.NoError(t, s.stopExecution(context.Background()), "retry succeeds only after physical cleanup is confirmed")
	require.Nil(t, s.execution)
	require.NoError(t, s.stopExecution(context.Background()))
	// Reopening the journal demonstrates retained and eventually reconciled proof.
	reopened, err := host.NewBroker(e.config)
	require.NoError(t, err)
	defer reopened.Close()
	st, err := reopened.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, host.Gone, st.Phase)
	require.False(t, st.CleanedAt.IsZero())
}

func (*lifecycleFixtureCluster) GuestIP(context.Context) (string, error) {
	return "", errors.New("fixture never discovers IP")
}

func TestHostFreshBuildIdentityDoesNotReplaceExistingInstallationPin(t *testing.T) {
	data, err := os.ReadFile("../../../../pkg/platform/desktopvm/testdata/catalog.json")
	require.NoError(t, err)
	first, _, err := parseExecutionCatalog(data)
	require.NoError(t, err)
	e, _, _ := newAdminFixture(t)
	require.NoError(t, e.trust.BindCatalog(first.ManifestSHA256))
	var manifest map[string]any
	require.NoError(t, json.Unmarshal(data, &manifest))
	manifest["sha256"] = strings.Repeat("d", 64)
	changed, err := json.Marshal(manifest)
	require.NoError(t, err)
	next, _, err := parseExecutionCatalog(changed)
	require.NoError(t, err)
	require.Equal(t, "sha256:"+strings.Repeat("d", 64), next.Image, "fresh trusted builds need no source-code disk pin")
	require.ErrorContains(t, e.trust.BindCatalog(next.ManifestSHA256), "new installation required")
	require.NoError(t, e.trust.BindCatalog(first.ManifestSHA256), "failed replacement preserves the installed identity")
}

func TestLocalAdminStopRetainsAuthenticatedCleanup(t *testing.T) {
	e, _, h := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	policy := e.relayPolicy.DeepCopy()
	server := httptest.NewUnstartedServer(e.current.Load().bridge)
	server.TLS = e.current.Load().authority.TLSConfig()
	server.StartTLS()
	defer server.Close()
	cfg, err := e.trust.Identity().ClientTLSConfig()
	require.NoError(t, err)
	c, err := host.NewBridgeClient(server.URL, cfg)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	e.adminHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/stop", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotNil(t, e.relayPolicy, "local stop must retain the exact relay")
	require.Equal(t, policy.UID, e.relayPolicy.UID)
	req := host.BridgeRequest{Handle: h, Scope: executionlease.Scope{InstallationID: e.trust.InstallationID(), OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}}
	out, err := c.Call(context.Background(), "status", req)
	require.NoError(t, err)
	require.Equal(t, host.Gone, out.State.Phase)
	require.False(t, out.State.CleanedAt.IsZero())
	_, err = c.Call(context.Background(), "exec", req)
	require.EqualError(t, err, "Desktop bridge: execution disabled by local stop")
	foreign, err := host.NewBridgeIdentity()
	require.NoError(t, err)
	certificate, err := tls.X509KeyPair(foreign.ClientCertificate, foreign.ClientKey)
	require.NoError(t, err)
	foreignConfig := cfg.Clone()
	foreignConfig.Certificates = []tls.Certificate{certificate}
	foreignClient, err := host.NewBridgeClient(server.URL, foreignConfig)
	require.NoError(t, err)
	_, err = foreignClient.Call(context.Background(), "status", req)
	require.Error(t, err)
	require.NotEqual(t, "Desktop bridge: execution disabled by local stop", err.Error())
}

func TestLocalStopPollValidatesPolicyReadOnlyAndNeverReopens(t *testing.T) {
	for _, mutation := range []string{"metadata", "spec", "nonce", "missing", "replaced", "deleting", "owner", "pending", "endpoint"} {
		t.Run(mutation, func(t *testing.T) {
			e, _, _ := newAdminFixture(t)
			require.NoError(t, e.ensureRelayPolicy(context.Background()))
			response := httptest.NewRecorder()
			e.adminHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/stop", nil))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			p := e.relayPolicy.DeepCopy()
			if mutation == "missing" {
				require.NoError(t, e.reader.Delete(context.Background(), p))
			} else if mutation == "replaced" {
				require.NoError(t, e.reader.Delete(context.Background(), p))
				p.UID = "replacement"
				p.ResourceVersion = ""
				require.NoError(t, e.reader.(*adminFixtureAPI).Client.Create(context.Background(), p))
			} else {
				switch mutation {
				case "metadata":
					p.Labels = map[string]string{"test": "changed"}
				case "spec":
					p.Spec.Egress = nil
				case "nonce":
					p.Annotations[relayCreateAnnotation] = "foreign"
				case "owner":
					p.OwnerReferences[0].UID = "foreign"
				case "deleting":
					p.Finalizers = []string{"fixture.invalid/retain"}
				case "pending":
					e.relayPolicyPending = p.DeepCopy()
					e.relayPolicyPending.UID = ""
				case "endpoint":
					e.relayIP = "192.168.64.13"
				}
				require.NoError(t, e.reader.Update(context.Background(), p))
				if mutation == "deleting" {
					require.NoError(t, e.reader.Delete(context.Background(), p))
				}
			}
			err := e.checkTrust(context.Background())
			if mutation == "metadata" {
				require.NoError(t, err)
				require.True(t, e.current.Load().bridge.CleanupOnly())
				return
			}
			require.Error(t, err)
			require.False(t, e.current.Load().bridge.CleanupOnly())
			response = httptest.NewRecorder()
			e.adminHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/stop", nil))
			require.NotEqual(t, http.StatusOK, response.Code)
			require.False(t, e.current.Load().bridge.CleanupOnly())
		})
	}
}
func TestLocalStopFencesBeforeLifecycleLock(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	e.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.adminHandler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/stop", nil))
	}()
	defer func() { e.mu.Unlock(); <-done }()
	// A fresh unknown intent on each probe cannot reuse an earlier reservation.
	probe := 0
	require.Eventually(t, func() bool {
		probe++
		_, err := e.broker.Recover(context.Background(), executionlease.Scope{InstallationID: e.trust.InstallationID(), OwnerUID: "owner", ToolCallUID: fmt.Sprint("late-", probe), AttemptID: "late", PolicyDigest: "policy"})
		return err != nil
	}, time.Second, time.Millisecond)
}

func TestLocalStopPersistenceFailureRetainsOwnershipAndCannotReopen(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	trustFile := filepath.Join(filepath.Dir(e.config.Directory), "trust", "trust.json")
	backup := trustFile + ".fixture-backup"
	require.NoError(t, os.Rename(trustFile, backup))
	require.NoError(t, os.Mkdir(trustFile, 0700))
	require.Error(t, e.localAdminStop(context.Background()))
	require.True(t, e.trust.Disabled())
	require.False(t, e.current.Load().bridge.CleanupOnly())
	require.NotNil(t, e.relayPolicy)
	_, err := host.NewBroker(e.config)
	require.Error(t, err, "failed stop must retain journal ownership")
	require.NoError(t, os.Remove(trustFile))
	require.NoError(t, os.Rename(backup, trustFile))
	require.Error(t, e.localAdminStop(context.Background()), "later successful save cannot undo full revocation")
}
func TestDisabledBindingRestartRejectsAllRemoteMethods(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	require.NoError(t, e.localAdminStop(context.Background()))
	require.NoError(t, e.broker.Close())
	require.NoError(t, e.bind())
	require.False(t, e.current.Load().bridge.CleanupOnly())
	for _, method := range []string{"recover", "revoke", "destroy", "status", "challenge", "grant", "ensure", "exec", "put", "get", "unknown"} {
		request := httptest.NewRequest(http.MethodPost, "/"+method, strings.NewReader("{}"))
		request.TLS = adminFixtureTLS(t, e)
		response := httptest.NewRecorder()
		e.current.Load().bridge.ServeHTTP(response, request)
		require.Equal(t, http.StatusUnauthorized, response.Code, method)
	}
	require.NoError(t, e.localAdminStop(context.Background()), "restarted disabled installation must be able to finish full cleanup")
}

func TestRestartedDisabledInstallationCanFinishLocalStopWithoutRelayPolicy(t *testing.T) {
	e, _, handle := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	require.NoError(t, e.adminAction(context.Background(), false))
	require.NoError(t, e.broker.Close())
	require.NoError(t, e.bind())
	require.True(t, e.startedDisabled)
	require.Nil(t, e.relayPolicy)
	require.NoError(t, e.localAdminStop(context.Background()))
	require.False(t, e.current.Load().bridge.CleanupOnly())
	state, err := e.broker.Status(context.Background(), handle)
	require.NoError(t, err)
	require.Equal(t, host.Gone, state.Phase)
}
func adminFixtureTLS(t *testing.T, e *executionHost) *tls.ConnectionState {
	t.Helper()
	identity := e.trust.Identity()
	pair, err := tls.X509KeyPair(identity.ClientCertificate, identity.ClientKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	require.NoError(t, err)
	return &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}, PeerCertificates: []*x509.Certificate{cert}}
}

type stubbornAdminBody struct {
	entered, release chan struct{}
	once             sync.Once
}

func (b *stubbornAdminBody) Read([]byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return 0, io.EOF
}
func (*stubbornAdminBody) Close() error { return nil }
func TestResetDrainTimeoutRetainsOldBindingAndJournal(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	old := e.current.Load()
	body := &stubbornAdminBody{entered: make(chan struct{}), release: make(chan struct{})}
	request := httptest.NewRequest(http.MethodPost, "/status", body)
	request.TLS = adminFixtureTLS(t, e)
	returned := make(chan struct{})
	go func() { defer close(returned); old.bridge.ServeHTTP(httptest.NewRecorder(), request) }()
	<-body.entered
	start := time.Now()
	err := e.adminAction(context.Background(), true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 7*time.Second)
	require.Same(t, old, e.current.Load())
	require.True(t, e.trust.Disabled())
	_, err = host.NewBroker(e.config)
	require.Error(t, err, "undrained request must retain old journal")
	close(body.release)
	<-returned
	require.NoError(t, e.adminAction(context.Background(), true))
	require.NotSame(t, old, e.current.Load())
}
func TestLocalStopFailedCleanupDoesNotPublishPositiveObservation(t *testing.T) {
	e, p, h := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	p.cleanupErr = errors.New("synthetic cleanup uncertainty")
	require.Error(t, e.localAdminStop(context.Background()))
	require.False(t, e.current.Load().bridge.CleanupOnly())
	st, err := e.broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.NotEqual(t, host.Gone, st.Phase)
	require.True(t, st.CleanedAt.IsZero())
}
func TestLocalStopChangedTrustCannotPublishOrRecover(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	var authority api.SandboxExecutionAuthority
	require.NoError(t, e.reader.Get(context.Background(), e.trust.AuthorityKey(), &authority))
	authority.Spec.Enabled = false
	require.NoError(t, e.reader.Update(context.Background(), &authority))
	require.Error(t, e.localAdminStop(context.Background()))
	authority.Spec.Enabled = true
	require.NoError(t, e.reader.Update(context.Background(), &authority))
	require.Error(t, e.localAdminStop(context.Background()))
	require.False(t, e.current.Load().bridge.CleanupOnly())
}

type signalReadBody struct {
	io.ReadCloser
	entered chan struct{}
	once    sync.Once
}

func (b *signalReadBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	return b.ReadCloser.Read(p)
}
func TestResetDrainsBlockedNetworkBodyBeforeReplacement(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	old := e.current.Load()
	entered := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = &signalReadBody{ReadCloser: r.Body, entered: entered}
		old.bridge.ServeHTTP(w, r)
	}))
	server.TLS = old.authority.TLSConfig()
	server.StartTLS()
	defer server.Close()
	cfg, err := e.trust.Identity().ClientTLSConfig()
	require.NoError(t, err)
	conn, err := tls.Dial("tcp", strings.TrimPrefix(server.URL, "https://"), cfg)
	require.NoError(t, err)
	defer conn.Close()
	_, err = fmt.Fprintf(conn, "POST /status HTTP/1.1\r\nHost: desktop-execution\r\nContent-Length: 100\r\n\r\n{")
	require.NoError(t, err)
	<-entered
	require.NoError(t, e.adminAction(context.Background(), true))
	require.NotSame(t, old, e.current.Load())
}

func TestAdminHTTPServerFailureFullyRevokes(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	runCtx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	defer cancel()
	cluster := &startupFixtureCluster{listener: &startupFixtureListener{done: make(chan struct{})}}
	support, err := os.MkdirTemp("/private/tmp", "oap-desktop-vm-admin-failure-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(support)) })
	logFile, err := os.Create(filepath.Join(support, "fixture.log"))
	require.NoError(t, err)
	defer logFile.Close()
	s := &desktopState{support: support, executionProvider: cluster, out: io.Discard, logFile: logFile, executionEnabled: true}
	require.NoError(t, s.startBoundExecution(context.Background(), runCtx, e))
	defer func() { require.NoError(t, e.close(context.Background())) }()
	require.NoError(t, e.adminListener.Close())
	require.Eventually(t, e.trust.Disabled, time.Second, time.Millisecond, "loss of local admin HTTP server must fully revoke")
	require.False(t, e.current.Load().bridge.CleanupOnly())
}

func TestLocalAdminStopDuringShutdownRetriesFullCleanup(t *testing.T) {
	e, p, h := newAdminFixture(t)
	e.closing = true
	e.current.Load().bridge.FenceInstallation()
	p.cleanupErr = errors.New("cleanup still pending")
	require.ErrorContains(t, e.localAdminStop(context.Background()), "cleanup still pending")
	p.cleanupErr = nil
	require.NoError(t, e.localAdminStop(context.Background()))
	require.False(t, e.current.Load().bridge.CleanupOnly())
	st, err := e.broker.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, host.Gone, st.Phase)
}

type unavailableStopAPI struct {
	client.Client
	unavailable bool
}

func (c *unavailableStopAPI) Get(ctx context.Context, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.unavailable {
		return errors.New("synthetic API unavailable")
	}
	return c.Client.Get(ctx, k, obj, opts...)
}
func TestCleanupOnlyUnavailablePollPermanentlyRevokes(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	require.NoError(t, e.localAdminStop(context.Background()))
	c := &unavailableStopAPI{Client: e.reader, unavailable: true}
	e.reader = c
	require.ErrorContains(t, e.checkTrust(context.Background()), "synthetic API unavailable")
	require.False(t, e.current.Load().bridge.CleanupOnly())
	c.unavailable = false
	require.NoError(t, e.checkTrust(context.Background()))
	require.Error(t, e.localAdminStop(context.Background()))
	require.False(t, e.current.Load().bridge.CleanupOnly())
}
