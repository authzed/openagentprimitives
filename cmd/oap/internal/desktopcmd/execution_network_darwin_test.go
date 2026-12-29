//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"io"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
)

func TestExecutionOperatorActivationRequiresRelayPolicy(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	require.NoError(t, networkingv1.AddToScheme(e.reader.Scheme()))
	e.reader = policyBeforeActivationAPI{e.reader}
	require.NoError(t, e.configureOperator(context.Background()))
	var policies networkingv1.NetworkPolicyList
	require.NoError(t, e.reader.List(context.Background(), &policies))
	require.Len(t, policies.Items, 1, "operator transport must have its exact opt-in egress policy before activation")
}

func TestExecutionRelayPolicyRejectsUnverifiedAddresses(t *testing.T) {
	for _, ip := range []string{"", "localhost", "192.168.64.12:5053", "192.168.064.12", "::ffff:192.168.64.12", "127.0.0.1", "8.8.8.8", "192.168.64.13"} {
		t.Run(ip, func(t *testing.T) {
			e, _, _ := newAdminFixture(t)
			e.relayIP = ip
			require.Error(t, e.configureOperator(context.Background()))
			var policies networkingv1.NetworkPolicyList
			require.NoError(t, e.reader.List(context.Background(), &policies))
			require.Empty(t, policies.Items)
		})
	}
}

func TestExecutionRelayPolicyLifecycleWithRealAPI(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	require.NoError(t, env.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cloud.WebdServiceNamespace}}))
	trustPath := filepath.Join(t.TempDir(), "trust")
	trust, err := host.OpenBootstrap(trustPath)
	require.NoError(t, err)
	defer trust.Close()
	require.NoError(t, trust.Provision(ctx, env.Client, cloud.WebdServiceNamespace, "https://192.168.64.12:5053"))
	e := &executionHost{reader: env.Client, trust: trust, relayIP: "192.168.64.12", config: host.Config{Directory: filepath.Join(filepath.Dir(trustPath), "journal")}}
	require.NoError(t, e.ensureRelayPolicy(ctx))
	p := e.relayPolicy.DeepCopy()
	require.NotEmpty(t, p.UID)
	require.Equal(t, map[string]string{"app.kubernetes.io/name": "spicebox-operator"}, p.Spec.PodSelector.MatchLabels)
	require.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, p.Spec.PolicyTypes)
	require.Len(t, p.Spec.Egress, 1)
	rule := p.Spec.Egress[0]
	require.Len(t, rule.To, 1)
	require.Equal(t, "192.168.64.12/32", rule.To[0].IPBlock.CIDR)
	require.Empty(t, rule.To[0].IPBlock.Except)
	require.Nil(t, rule.To[0].PodSelector)
	require.Nil(t, rule.To[0].NamespaceSelector)
	require.Len(t, rule.Ports, 1)
	require.Equal(t, corev1.ProtocolTCP, *rule.Ports[0].Protocol)
	require.Equal(t, int32(5053), rule.Ports[0].Port.IntVal)
	require.Nil(t, rule.Ports[0].EndPort)
	// Repair only an owned object's spec with API optimistic concurrency.
	p.Spec.Egress = nil
	require.NoError(t, env.Client.Update(ctx, p))
	require.NoError(t, e.ensureRelayPolicy(ctx))
	require.Len(t, e.relayPolicy.Spec.Egress, 1)
	// Finalizers make successful Delete insufficient as positive absence proof.
	p = e.relayPolicy.DeepCopy()
	p.Finalizers = []string{"test.example/retain"}
	require.NoError(t, env.Client.Update(ctx, p))
	require.Error(t, e.removeRelayPolicy(ctx))
	require.NotNil(t, e.relayPolicy)
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(p), p))
	p.Finalizers = nil
	require.NoError(t, env.Client.Update(ctx, p))
	require.NoError(t, e.removeRelayPolicy(ctx))
	require.Nil(t, e.relayPolicy)
	// Recreated unrelated object at the same name must never be adopted/deleted.
	p = &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{}}}
	require.NoError(t, env.Client.Create(ctx, p))
	require.Error(t, e.ensureRelayPolicy(ctx))
	require.Nil(t, e.relayPolicy)
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(p), p))
	// Even a replacement copying all annotations/owners cannot bypass captured UID.
	require.NoError(t, env.Client.Delete(ctx, p))
	require.NoError(t, e.ensureRelayPolicy(ctx))
	old := e.relayPolicy.DeepCopy()
	require.NoError(t, env.Client.Delete(ctx, old))
	replacement := old.DeepCopy()
	replacement.ResourceVersion = ""
	replacement.UID = ""
	require.NoError(t, env.Client.Create(ctx, replacement))
	require.NotEqual(t, old.UID, replacement.UID)
	require.Error(t, e.removeRelayPolicy(ctx))
	require.Error(t, e.ensureRelayPolicy(ctx))
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(replacement), replacement))
}

type denyRelayDelete struct{ client.Client }

func (c denyRelayDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
		return errors.New("injected policy persistence failure")
	}
	return c.Client.Delete(ctx, obj, opts...)
}
func TestExecutionPolicyCleanupFailureStillRevokesAndRetainsOwnership(t *testing.T) {
	e, _, handle := newAdminFixture(t)
	require.NoError(t, e.ensureRelayPolicy(context.Background()))
	e.reader = denyRelayDelete{e.reader}
	e.cancel = func() {}
	e.server = &http.Server{}
	e.admin = &http.Server{}
	require.ErrorContains(t, e.close(context.Background()), "injected policy persistence failure")
	state, err := e.broker.Status(context.Background(), handle)
	require.NoError(t, err)
	require.Equal(t, host.Gone, state.Phase)
	require.True(t, state.Revoked)
	require.False(t, state.CleanedAt.IsZero())
	require.False(t, e.closed)
	require.True(t, e.closing)
	require.NotNil(t, e.relayPolicy)
	require.Error(t, e.adminAction(context.Background(), true), "cleanup uncertainty must keep reset admission closed")
	e.reader = e.reader.(denyRelayDelete).Client
	require.NoError(t, e.close(context.Background()))
	require.True(t, e.closed)
	require.Nil(t, e.relayPolicy)
}

type policyBeforeActivationAPI struct{ client.Client }

func (c policyBeforeActivationAPI) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*appsv1.Deployment); ok {
		var policies networkingv1.NetworkPolicyList
		if err := c.List(ctx, &policies); err != nil {
			return err
		}
		if len(policies.Items) != 1 {
			return errors.New("operator activation preceded relay policy")
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}

type ambiguousRelayCreateAPI struct {
	client.Client
	delayed           *networkingv1.NetworkPolicy
	delay, missingUID bool
	createCalls       int
	beforeCreate      func(*networkingv1.NetworkPolicy)
}

func (c *ambiguousRelayCreateAPI) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	p, ok := obj.(*networkingv1.NetworkPolicy)
	if !ok {
		return c.Client.Create(ctx, obj, opts...)
	}
	if c.beforeCreate != nil {
		c.beforeCreate(p)
	}
	c.createCalls++
	if c.delay {
		c.delayed = p.DeepCopy()
		return context.DeadlineExceeded
	}
	if err := c.Client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	if c.missingUID {
		p.UID = ""
		return nil
	}
	return context.DeadlineExceeded
}
func TestExecutionAmbiguousPolicyCreateRetainsReconciliation(t *testing.T) {
	for _, mode := range []string{"committed timeout", "missing response UID", "delayed commit"} {
		t.Run(mode, func(t *testing.T) {
			e, _, _ := newAdminFixture(t)
			c := &ambiguousRelayCreateAPI{Client: e.reader, delay: mode == "delayed commit", missingUID: mode == "missing response UID"}
			e.reader = c
			require.Error(t, e.ensureRelayPolicy(context.Background()))
			if c.delay {
				require.Error(t, e.removeRelayPolicy(context.Background()), "one 404 cannot fence a delayed API write")
				require.Error(t, e.ensureRelayPolicy(context.Background()), "pending intent must not issue another create")
				require.Equal(t, 1, c.createCalls)
				require.NoError(t, c.Client.Create(context.Background(), c.delayed))
			}
			require.NoError(t, e.removeRelayPolicy(context.Background()))
			var policies networkingv1.NetworkPolicyList
			require.NoError(t, c.List(context.Background(), &policies))
			require.Empty(t, policies.Items, "committed grant must be reconciled and removed")
		})
	}
}

func TestExecutionPendingCreateRefusesUnrelatedOrWrongNonce(t *testing.T) {
	for _, mode := range []string{"unrelated", "copied owner wrong nonce"} {
		t.Run(mode, func(t *testing.T) {
			e, _, _ := newAdminFixture(t)
			c := &ambiguousRelayCreateAPI{Client: e.reader, delay: true}
			e.reader = c
			require.Error(t, e.ensureRelayPolicy(context.Background()))
			p := c.delayed.DeepCopy()
			if mode == "unrelated" {
				p.OwnerReferences = nil
			} else {
				p.Annotations["oap.authzed.com/desktop-execution-policy-create"] = "different"
			}
			require.NoError(t, c.Client.Create(context.Background(), p))
			require.Error(t, e.removeRelayPolicy(context.Background()))
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(p), p))
		})
	}
}

type startupRelayFailureAPI struct {
	client.Client
	failDelete bool
}

func (c *startupRelayFailureAPI) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*appsv1.Deployment); ok {
		return errors.New("injected operator activation failure")
	}
	return c.Client.Update(ctx, obj, opts...)
}
func (c *startupRelayFailureAPI) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*networkingv1.NetworkPolicy); ok && c.failDelete {
		return errors.New("injected startup policy delete failure")
	}
	return c.Client.Delete(ctx, obj, opts...)
}

type startupFixtureListener struct {
	done chan struct{}
	once sync.Once
}

func (l *startupFixtureListener) Accept() (net.Conn, error) { <-l.done; return nil, net.ErrClosed }
func (l *startupFixtureListener) Close() error              { l.once.Do(func() { close(l.done) }); return nil }
func (l *startupFixtureListener) Addr() net.Addr            { return &net.UnixAddr{Name: "fixture", Net: "unix"} }

type startupFixtureCluster struct{ listener *startupFixtureListener }

func (p *startupFixtureCluster) ExecutionListener() (net.Listener, error)   { return p.listener, nil }
func (p *startupFixtureCluster) ExecutionRelay(context.Context, bool) error { return nil }
func TestExecutionStartupFailureRetainsPolicyOwnerForStopRetry(t *testing.T) {
	e, _, handle := newAdminFixture(t)
	c := &startupRelayFailureAPI{Client: e.reader, failDelete: true}
	e.reader = c
	runCtx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	defer cancel()
	cluster := &startupFixtureCluster{listener: &startupFixtureListener{done: make(chan struct{})}}
	support, err := os.MkdirTemp("/private/tmp", "relay-fix-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(support)) })
	logFile, err := os.Create(filepath.Join(support, "test.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = logFile.Close() })
	s := &desktopState{support: support, executionProvider: cluster, out: io.Discard, logFile: logFile, executionEnabled: true}
	err = s.startBoundExecution(context.Background(), runCtx, e)
	require.ErrorContains(t, err, "injected operator activation failure")
	require.ErrorContains(t, err, "injected startup policy delete failure")
	require.True(t, e == s.execution, "startup cleanup uncertainty must remain reachable through normal stop")
	require.ErrorContains(t, s.startExecution(context.Background()), "cleanup unresolved")
	require.True(t, e.trust.Disabled())
	_, statErr := os.Stat(filepath.Join(support, "execution-admin.sock"))
	require.NoError(t, statErr)
	other, lockErr := host.OpenBootstrap(filepath.Join(filepath.Dir(e.config.Directory), "trust"))
	if other != nil {
		_ = other.Close()
	}
	require.Error(t, lockErr, "startup must retain trust ownership lock")
	require.False(t, e.closed)
	require.True(t, e.closing)
	require.NotNil(t, e.relayPolicy)
	require.Error(t, e.adminAction(context.Background(), true), "failed startup must not reopen admission")
	state, err := e.broker.Status(context.Background(), handle)
	require.NoError(t, err)
	require.Equal(t, host.Gone, state.Phase)
	require.False(t, state.CleanedAt.IsZero())
	c.failDelete = false
	require.NoError(t, s.stopExecution(context.Background()))
	require.Nil(t, s.execution)
	var policies networkingv1.NetworkPolicyList
	require.NoError(t, c.List(context.Background(), &policies))
	require.Empty(t, policies.Items)
}

func (p *startupFixtureCluster) GuestIP(context.Context) (string, error) { return "192.168.64.12", nil }

func TestExecutionPolicyIntentSurvivesOwnerReconstruction(t *testing.T) {
	for _, mode := range []string{"committed response lost", "late commit after restart 404", "wrong nonce after restart"} {
		t.Run(mode, func(t *testing.T) {
			e, _, _ := newAdminFixture(t)
			c := &ambiguousRelayCreateAPI{Client: e.reader, delay: mode != "committed response lost"}
			e.reader = c
			require.Error(t, e.ensureRelayPolicy(context.Background()))
			// Simulate process loss: release locks, never run policy cleanup.
			require.NoError(t, e.broker.Close())
			require.NoError(t, e.trust.Close())
			trust, err := host.OpenBootstrap(filepath.Join(filepath.Dir(e.config.Directory), "trust"))
			require.NoError(t, err)
			replacement := &executionHost{trust: trust, reader: c, config: e.config, profile: e.profile, relayIP: e.relayIP}
			require.NoError(t, replacement.bind())
			t.Cleanup(func() { _ = replacement.broker.Close(); _ = trust.Close() })
			require.Error(t, replacement.ensureRelayPolicy(context.Background()), "restart must retain unknown create outcome instead of issuing/adopting another request")
			require.Equal(t, 1, c.createCalls)
			if c.delay {
				require.Error(t, replacement.removeRelayPolicy(context.Background()), "restart must not clear unknown UID on one 404")
				require.Error(t, replacement.adminAction(context.Background(), true), "reset cannot forget a durable unknown grant")
				require.True(t, replacement.trust.Disabled())
				if mode == "wrong nonce after restart" {
					c.delayed.Annotations[relayCreateAnnotation] = "other-write"
				}
				require.NoError(t, c.Client.Create(context.Background(), c.delayed))
			}
			if mode == "wrong nonce after restart" {
				require.Error(t, replacement.removeRelayPolicy(context.Background()))
				return
			}
			require.NoError(t, replacement.removeRelayPolicy(context.Background()))
			var policies networkingv1.NetworkPolicyList
			require.NoError(t, c.List(context.Background(), &policies))
			require.Empty(t, policies.Items)
			_, err = os.Stat(replacement.relayPolicyIntentPath())
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestExecutionPolicyIntentPrecedesWriteAndRejectsUnsafeRecovery(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	c := &ambiguousRelayCreateAPI{Client: e.reader}
	c.beforeCreate = func(p *networkingv1.NetworkPolicy) {
		info, err := os.Stat(e.relayPolicyIntentPath())
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
		require.Less(t, info.Size(), int64(4096))
		data, err := os.ReadFile(e.relayPolicyIntentPath())
		require.NoError(t, err)
		persisted, err := e.decodeRelayPolicyIntent(data)
		require.NoError(t, err)
		require.Empty(t, persisted.UID)
		require.Equal(t, p.Annotations[relayCreateAnnotation], persisted.Annotations[relayCreateAnnotation])
	}
	e.reader = c
	require.Error(t, e.ensureRelayPolicy(context.Background()))
	require.Equal(t, 1, c.createCalls)
	data, err := os.ReadFile(e.relayPolicyIntentPath())
	require.NoError(t, err)
	var record relayPolicyIntent
	require.NoError(t, json.Unmarshal(data, &record))
	record.Name = "unrelated-policy"
	invalid, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(e.relayPolicyIntentPath(), invalid, 0600))
	require.Error(t, e.loadRelayPolicyIntent())
	require.NoError(t, os.WriteFile(e.relayPolicyIntentPath(), data, 0600))
	require.NoError(t, os.Chmod(e.relayPolicyIntentPath(), 0644))
	require.Error(t, e.loadRelayPolicyIntent())
	require.NoError(t, os.Remove(e.relayPolicyIntentPath()))
	target := filepath.Join(filepath.Dir(e.config.Directory), "intent-target")
	require.NoError(t, os.WriteFile(target, data, 0600))
	require.NoError(t, os.Symlink(target, e.relayPolicyIntentPath()))
	require.Error(t, e.loadRelayPolicyIntent())
}
func TestExecutionPolicyIntentPersistenceFailurePreventsAPIWrite(t *testing.T) {
	e, _, _ := newAdminFixture(t)
	c := &ambiguousRelayCreateAPI{Client: e.reader}
	e.reader = c
	require.NoError(t, os.Mkdir(e.relayPolicyIntentPath(), 0700))
	require.Error(t, e.ensureRelayPolicy(context.Background()))
	require.Zero(t, c.createCalls)
	require.Error(t, e.removeRelayPolicy(context.Background()), "unproven write intent cannot be silently cleared")
}
