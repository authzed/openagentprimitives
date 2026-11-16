//go:build integration && desktopvm && darwin && arm64 && cgo

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/authz/adoptguard"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/authz/revocation"
	az "github.com/authzed/openagentprimitives/pkg/authz/spicedb"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentclass"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/spiceboxsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/spiceboxtoolspec"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/controllers/toolcall"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	lifecyclekind "github.com/authzed/openagentprimitives/pkg/memory/kinds/lifecycle"
	"github.com/authzed/openagentprimitives/pkg/memory/provenance"
	"github.com/authzed/openagentprimitives/pkg/memory/publisherkeys"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	desktopkind "github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/desktopvm"
	toolspecregistry "github.com/authzed/openagentprimitives/pkg/tools/toolspec/registry"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sync"
	"testing"
	"time"
)

type nativeExecutionFixture struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	env                 *testenv.Env
	bootstrap           *host.Bootstrap
	broker              *host.Broker
	observed            *holdObservedProvider
	runtime             *holdObservedRuntime
	rt                  sandboxkinds.Runtime
	callController      *toolcall.Reconciler
	sessionController   *agentsession.Reconciler
	owner               *api.AgentSession
	agentClass          *api.AgentClass
	channel             *api.Channel
	bundle              *api.SpiceboxSession
	store               *blob.Store
	signed              memory.Memory
	standing            *az.Client
	published           *holdPublished
	keys                *publisherkeys.Registry
	journal, root       string
	evidence            *nativeHoldEvidence
	captureRecord       func(host.Record)
	save, cleanupBroker func()
	stopBroker          func() error
}

func newNativeExecutionFixture(t *testing.T, inputs holdNativeInputs, execution holdExecutionBundle, scenario nativeFixtureScenario, credentialKind string) *nativeExecutionFixture {
	t.Helper()
	var err error
	budget, err := nativeScenarioBudget(scenario)
	require.NoError(t, err)
	// Validate every required selected executable and the binary pin before any
	// fixture setup or service. Do not unset overrides or mutate sibling tests'
	// process environment to make an unsafe invocation appear safe.
	for _, name := range []string{"kube-apiserver", "etcd", "kubectl"} {
		st, err := os.Lstat(filepath.Join(inputs.EnvtestAssets, name))
		require.NoError(t, err)
		require.True(t, st.Mode().IsRegular(), "approved envtest executable must be a regular file: %s", name)
		require.NotZero(t, st.Mode()&0111, "approved envtest executable must be executable: %s", name)
	}
	st, err := os.Lstat(inputs.SpiceDBBinary)
	require.NoError(t, err)
	require.True(t, st.Mode().IsRegular(), "reviewed SpiceDB input must be a regular file")
	require.NotZero(t, st.Mode()&0111, "reviewed SpiceDB input must be executable")
	holdFileHash(t, inputs.SpiceDBBinary, inputs.SpiceDBSHA256)

	// Owned evidence survives test failures. Cleanup never removes this root; a
	// later reviewer may remove it only after native absence/storage proof.
	prefix := "oap-sh-"
	if credentialKind != "" {
		prefix = "oap-cw-"
	}
	root, err := os.MkdirTemp("/private/tmp", prefix)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(root, 0700))
	evidence := nativeHoldEvidence{Root: root}
	if credentialKind != "" {
		evidence.Credential = &nativeCredentialEvidence{Kind: credentialKind}
	}
	var runtimeObservation *holdObservedRuntime
	var observed *holdObservedProvider
	var diagnosticOwnership host.Ownership
	captureDiagnostics := func() {
		if observed != nil && diagnosticOwnership.Directory != "" {
			evidence.retainDiagnostics(observed.AcceptanceObserveTransport(diagnosticOwnership), observed.AcceptanceObserveGuestStartup(diagnosticOwnership))
		}
	}
	save := func() {
		if runtimeObservation != nil {
			evidence.RevocationCalls, evidence.RevocationOverflow = runtimeObservation.observations()
			evidence.Ensure = runtimeObservation.ensureSnapshot()
			evidence.ReconcileError = runtimeObservation.reconcileFailure()
		}
		if observed != nil {
			evidence.Guest, evidence.Stream = observed.progress()
		}
		captureDiagnostics()
		data, err := nativeFixtureEvidenceJSON(evidence)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, "evidence.pending"), data, 0600))
		require.NoError(t, os.Rename(filepath.Join(root, "evidence.pending"), filepath.Join(root, "evidence.json")))
	}
	if credentialKind == "" {
		t.Logf("owned SessionHold evidence: %s", root)
	} else {
		t.Logf("owned native credential evidence: %s", root)
	}
	t.Cleanup(save)
	worker := filepath.Join(execution.Directory, "apvmworker")
	image := filepath.Join(execution.Directory, "execution.raw")
	manifest := filepath.Join(execution.Directory, "execution.manifest.json")
	holdFileHash(t, worker, execution.WorkerSHA256)
	holdFileHash(t, image, execution.ImageSHA256)
	holdFileHash(t, manifest, execution.CatalogSHA256)
	data, err := os.ReadFile(manifest)
	require.NoError(t, err)
	catalog, err := host.ParsePreparedCatalog(data)
	require.NoError(t, err)
	require.Equal(t, execution.ImageSHA256, catalog.SHA256)
	require.Equal(t, execution.WorkerSHA256, catalog.WorkerSHA256)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	t.Cleanup(cancel)
	env := testenv.Start(t) // explicit returned REST client only; never ambient config
	standing := startNativeStanding(t, root, inputs, scenario)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keys := publisherkeys.New()
	require.NoError(t, keys.Add("system:operator", provenance.KeyID(pub), pub))
	local := memory.NewLocal(inmem.NewBackend(), memory.WithProvenanceVerifier(provenance.NewWriteVerifier(keys)))
	signed := provenance.NewSigningMemory(local, provenance.NewSigner(priv, "system:operator"))
	lifecyclekind.Setup(signed)
	t.Cleanup(lifecyclekind.Teardown)
	published := &holdPublished{}
	bootstrap, err := host.OpenBootstrap(filepath.Join(root, "trust"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bootstrap.Close()) })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		err := listener.Close()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("owned bridge listener close: %v", err)
		}
	})
	require.NoError(t, bootstrap.Provision(ctx, env.Client, "default", "https://"+listener.Addr().String()))
	authority := &executionlease.KubernetesAuthority{Client: env.Client, Reader: env.Client, Installation: bootstrap.AuthorityKey()}
	_, err = authority.ObserveInstallation(ctx)
	require.NoError(t, err)
	provider, err := native.New(native.Config{WorkerPath: worker, Image: native.Image{Path: image, SHA256: execution.ImageSHA256}, VsockPort: 5052})
	require.NoError(t, err)
	observed = &holdObservedProvider{Provider: provider}
	journal := filepath.Join(root, "journal")
	captureRecord := func(r host.Record) {
		diagnosticOwnership = r.Ownership
		evidence.Attempt = r.Scope.AttemptID
		evidence.Handle = r.Ownership.Handle
		evidence.OwnershipDirectory = r.Ownership.Directory
		if evidence.AbsoluteDeadline.IsZero() && !r.AbsoluteExpiry.IsZero() {
			evidence.AbsoluteDeadline = r.AbsoluteExpiry
		}
	}
	broker, err := host.NewBroker(host.Config{Directory: journal, InstallationID: bootstrap.InstallationID(), PublicKey: bootstrap.PublicKey(), Provider: observed, Limits: host.Limits{MaxConcurrent: 1, MaxQueued: 1, MaxRecords: 4096, CPUs: catalog.Profile.CPUs, MemoryBytes: catalog.Profile.MemoryBytes, DiskBytes: catalog.Profile.DiskBytes, OutputBytes: 2 << 20, FileBytes: catalog.Profile.MaxBufferedFileBytes, Files: 256, MaxDuration: time.Duration(catalog.Profile.MaxDurationSeconds) * time.Second}})
	require.NoError(t, err)
	var brokerStopOnce sync.Once
	var brokerStopErr error
	stopBroker := func() error { brokerStopOnce.Do(func() { brokerStopErr = broker.Close() }); return brokerStopErr }
	var brokerCleanupOnce sync.Once
	cleanupBroker := func() {
		brokerCleanupOnce.Do(func() {
			// This save runs after this owned cleanup, not merely before t.Cleanup.
			defer save()
			// A failed premarker gate still owns its actual journal reservation.
			if evidence.ToolCallUID != "" {
				r, err := holdReadRecord(journal, evidence.ToolCallUID)
				if err == nil {
					captureRecord(r)
				} else if !errors.Is(err, errHoldRecordPending) {
					t.Errorf("read owned cleanup identity: %v", err)
				}
			}
			captureDiagnostics() // Cache only: no new disk IO or RPC wait before trusted close.
			closeErr := stopBroker()
			result := struct {
				At                           time.Time
				BrokerCloseError             string
				GuestDirectory               string
				GuestStorageAbsent           *bool
				GuestStorageObservationError string
				AllActorBirthsAbsent         *bool
				ActorObservationError        string
			}{At: time.Now(), GuestDirectory: evidence.OwnershipDirectory}
			if evidence.OwnershipDirectory != "" {
				_, statErr := os.Lstat(evidence.OwnershipDirectory)
				absent := os.IsNotExist(statErr)
				result.GuestStorageAbsent = &absent
				evidence.GuestStorageAbsentObserved = absent
				if statErr != nil && !absent {
					result.GuestStorageObservationError = holdDiagnostic(statErr.Error())
					t.Errorf("owned guest storage observation: %v", statErr)
				}
			}

			if evidence.BirthObserved {
				absent := true
				for _, birth := range []native.ProcessIdentity{evidence.Birth.Helper, evidence.Birth.Supervisor, evidence.Birth.Physical} {
					gone, err := native.AcceptanceProcessAbsent(birth)
					if err != nil || !gone {
						absent = false
						result.ActorObservationError = holdDiagnostic(fmt.Sprintf("exact captured actor absence not confirmed: %v", err))
						t.Errorf("%s", result.ActorObservationError)
					}
				}
				result.AllActorBirthsAbsent = &absent
				evidence.AllActorBirthsAbsentObserved = absent
			}

			if closeErr != nil {
				result.BrokerCloseError = holdDiagnostic(closeErr.Error())
				t.Errorf("owned native termination/cleanup: %v", closeErr)
			}
			data, marshalErr := json.MarshalIndent(result, "", "  ")
			if marshalErr != nil {
				t.Errorf("encode owned cleanup result: %v", marshalErr)
				return
			}
			if writeErr := os.WriteFile(filepath.Join(root, "owned-cleanup.json"), data, 0600); writeErr != nil {
				t.Errorf("save owned cleanup result: %v", writeErr)
			}
		})
	}
	t.Cleanup(cleanupBroker)
	bridgeAuthority, err := host.NewBridgeAuthority(bootstrap.InstallationID(), bootstrap.Identity())
	require.NoError(t, err)
	bridge, err := host.NewBridge(host.BridgeConfig{Broker: broker, Authority: bridgeAuthority, Profile: host.Profile{Image: "sha256:" + catalog.SHA256, ManifestSHA256: execution.CatalogSHA256}})
	require.NoError(t, err)
	server := &http.Server{Handler: bridge, ReadHeaderTimeout: 5 * time.Second, ConnState: func(c net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			if err := bridgeAuthority.Track(c); err != nil {
				if closeErr := c.Close(); closeErr != nil {
					t.Errorf("close denied bridge connection: %v", closeErr)
				}
			}
		case http.StateClosed, http.StateHijacked:
			bridgeAuthority.Untrack(c)
		}
	}}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(tls.NewListener(listener, bridgeAuthority.TLSConfig())) }()
	t.Cleanup(func() {
		// Independent transport/API/service cleanup must still run after uncertain
		// VM cleanup. Keep every ownership/evidence root regardless of this result.
		cleanupBroker()
		if err := server.Close(); err != nil {
			t.Errorf("owned bridge close: %v", err)
		}
		select {
		case err := <-serveDone:
			if !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("owned bridge serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("owned bridge retirement timed out")
		}
	})

	t.Setenv("AP_EXECUTION_AUTHORITY", bootstrap.AuthorityKey().Namespace+"/"+bootstrap.AuthorityKey().Name)
	t.Setenv("AP_EXECUTION_SIGNING_SECRET", bootstrap.SigningKey().Name)
	t.Setenv("AP_DESKTOP_EXECUTION_BRIDGE_SECRET", bootstrap.TransportKey().Namespace+"/"+bootstrap.TransportKey().Name)
	authKey, signer, err := executionAuthorityConfig(ctx, env.Client)
	require.NoError(t, err)
	factories, err := desktopExecutionFactories(ctx, env.Client)
	require.NoError(t, err)
	rt, err := factories["desktop-vm"](sandboxkinds.Deps{})
	require.NoError(t, err)
	productionRuntime, ok := rt.(*desktopkind.Runtime)
	require.True(t, ok)
	runtimeObservation = &holdObservedRuntime{Runtime: productionRuntime}
	runtimes := sandboxkinds.Runtimes{"desktop-vm": runtimeObservation}
	registry, err := toolspecregistry.NewWithBuiltins(env.Client)
	require.NoError(t, err)
	store := blob.NewMem()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	callController := &toolcall.Reconciler{Client: env.Client, APIReader: env.Client, Scheme: env.Scheme, ExecutionAuthority: authKey, ExecutionSigner: signer, Runtimes: runtimes, ToolkitRegistry: registry, Store: store, TokenChecker: standing}
	owner, ac, ch, bundle := nativeAPIObjects(t, ctx, env, registry, runtimes, signed, standing, execution, scenario)
	allowedSecret := func(k types.NamespacedName) bool {
		return k.Namespace == "default" && k.Name == "native-model-placeholder"
	}
	secretReader := adoptguard.NewSecretReader(env.Client, env.Client, adoptguard.Warn, allowedSecret)
	cmReader := adoptguard.NewConfigMapReader(env.Client, env.Client, adoptguard.Warn, func(types.NamespacedName) bool { return false })
	sessionController := &agentsession.Reconciler{Client: env.Client, APIReader: env.Client, Memory: local, LifecycleMemory: signed, Tokens: tokens.NewRegistry(), SecretReader: secretReader, ConfigMapReader: cmReader, AuthzGranter: standing, StartChecker: standing, RevokePublisher: revocation.NewPublisher(holdRevokeRecorder{published})}
	sessionController.RunnerFactory = &agentsession.PodRunnerFactory{Client: env.Client, RunnerImage: "synthetic.invalid/never-started:fixture", OperatorURL: "http://127.0.0.1:1", NATSURL: "nats://127.0.0.1:1", SecretReader: secretReader}
	// Public production resolver establishes owner standing before any hold. The
	// actual AgentSession reconcile runs only after the hold exists, reaching its
	// real hold branch before runner creation; no model turn is needed.
	require.NoError(t, sessionController.ResolveAndWriteOwners(memory.WithSystemApproval(ctx, "fixture-owner-resolution"), owner, ch, ac))
	return &nativeExecutionFixture{ctx: ctx, cancel: cancel, env: env, bootstrap: bootstrap, broker: broker, observed: observed, runtime: runtimeObservation, rt: rt, callController: callController, sessionController: sessionController, owner: owner, agentClass: ac, channel: ch, bundle: bundle, store: store, signed: signed, standing: standing, published: published, keys: keys, journal: journal, root: root, evidence: &evidence, captureRecord: captureRecord, save: save, cleanupBroker: cleanupBroker, stopBroker: stopBroker}
}

func nativeAPIObjects(t *testing.T, ctx context.Context, env *testenv.Env, registry *toolspecregistry.Registry, runtimes sandboxkinds.Runtimes, signed memory.Memory, standing *az.Client, execution holdExecutionBundle, scenario nativeFixtureScenario) (*api.AgentSession, *api.AgentClass, *api.Channel, *api.SpiceboxSession) {
	t.Helper()
	selection, err := selectNativeScenario(scenario)
	require.NoError(t, err)
	canonical, err := identity.EmailReference(identity.Email("sessionhold-owner@example.invalid")).Canonical()
	require.NoError(t, err)
	ch := &api.Channel{ObjectMeta: metav1.ObjectMeta{Name: selection.name, Namespace: "default"}, Spec: api.ChannelSpec{Kind: "local", Role: "both", Owner: &api.ChannelOwnerPolicy{Explicit: "user:" + canonical.String()}}}
	ac := &api.AgentClass{ObjectMeta: metav1.ObjectMeta{Name: selection.name, Namespace: "default"}, Spec: api.AgentClassSpec{Model: &api.ModelConfig{Provider: "anthropic", Name: "claude-opus-4-7", APIKey: api.SecretKeyRef{Name: "native-model-placeholder", Key: "api-key"}}, SystemPrompt: api.PromptSource{Inline: "Synthetic qualification only; no runner/model may start"}, Budget: &api.BudgetConfig{MaxTurns: 1, MaxTokens: 100, MaxDuration: metav1.Duration{Duration: 5 * time.Minute}}}}
	owner := &api.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: selection.name, Namespace: "default", Annotations: map[string]string{api.AnnotationStartedByCanonicalID: "user:" + canonical.String(), api.AnnotationStartedByEmail: "sessionhold-owner@example.invalid", api.AnnotationStartedByExternalID: "synthetic-owner"}}, Spec: api.AgentSessionSpec{Class: selection.name, Prompt: api.PromptSource{Inline: "Synthetic native invocation hold"}, InputChannel: &api.ChannelBinding{Name: selection.name, Kind: "local", Key: "synthetic-owned-thread", Capabilities: []string{"text", "markdown"}}}}
	effects := api.ToolkitEffects{Reads: []string{}, Writes: []string{}, Network: api.ToolkitNetworkEffect{Destinations: []string{}}, Filesystem: api.ToolkitFsEffect{Paths: []string{}}, Creds: api.ToolkitCredsEffect{Required: []string{}, Writes: []string{}}}
	toolkit := &api.SpiceboxToolkit{ObjectMeta: metav1.ObjectMeta{Name: selection.name}, Spec: api.SpiceboxToolkitSpec{Name: selection.name, Version: "1", ToolkitRevision: selection.revision, Target: api.ToolkitTarget{Binary: selection.name}, Parser: api.ToolkitParserConfig{Kind: "declarative"}, Env: api.ToolkitEnv{Allowed: []api.ToolkitEnvVar{}}, Permission: &authz.Permission{StateImpact: "stateless"}, Subcommands: []api.ToolkitSubcommand{{Path: []string{selection.subcommand}, Effects: effects}}}}
	ts := &api.SpiceboxToolspec{ObjectMeta: metav1.ObjectMeta{Name: selection.name}, Spec: api.SpiceboxToolspecSpec{Name: selection.name, Version: "1", Toolkit: api.ToolspecToolkitRef{Name: selection.name, Revision: selection.revision}, AllowSubcommands: []string{selection.subcommand}}}
	class := &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: selection.name}, Spec: api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Network: api.SpiceboxNetwork{Mode: "none"}, Image: "sha256:" + execution.ImageSHA256, Resources: api.SpiceboxResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("3Gi"), EphemeralStorage: resource.MustParse("12Gi")}, Sandbox: api.SandboxBackend{Kind: "desktop-vm", Config: &apiextensions.JSON{Raw: []byte(`{"profile":"offline-kind-v1","manifestSHA256":"` + execution.CatalogSHA256 + `"}`)}}, Tools: []api.SpiceboxTool{{Name: selection.name, Command: []string{"/bin/sh", "-c", selection.command, selection.name}}}, Toolspecs: []api.ToolspecRef{{Name: selection.name}}}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "native-model-placeholder", Namespace: "default"}, StringData: map[string]string{"api-key": "synthetic-noncredential-never-used"}}
	for _, obj := range []client.Object{secret, ch, ac, toolkit, ts, class, owner} {
		require.NoError(t, env.Client.Create(ctx, obj))
	}
	classController := &agentclass.Reconciler{Client: env.Client, APIReader: env.Client, PlatformLinker: standing, StarterLinker: standing, SpiceDBSchema: standing}
	holdPoll(t, ctx, 15*time.Second, func() (bool, error) {
		_, err := classController.Reconcile(ctx, holdRequest(ac))
		if err != nil {
			return false, err
		}
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(ac), ac); err != nil {
			return false, err
		}
		return apimeta.IsStatusConditionTrue(ac.Status.Conditions, api.AgentClassConditionValid), nil
	})
	toolspecController := &spiceboxtoolspec.Reconciler{Client: env.Client, Registry: registry}
	holdPoll(t, ctx, 15*time.Second, func() (bool, error) {
		_, err := toolspecController.Reconcile(ctx, holdRequest(ts))
		if err != nil {
			return false, err
		}
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(ts), ts); err != nil {
			return false, err
		}
		return apimeta.IsStatusConditionTrue(ts.Status.Conditions, api.SpiceboxToolspecConditionValid), nil
	})
	bundle := &api.SpiceboxSession{ObjectMeta: metav1.ObjectMeta{Name: selection.name, Namespace: "default", Labels: map[string]string{"agentprimitives.authzed.com/agentsession": owner.Name}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: owner.Name, UID: owner.UID}}}, Spec: api.SpiceboxSessionSpec{Class: selection.name, Workspace: api.WorkspaceConfig{Mode: api.WorkspaceIsolated}}}
	require.NoError(t, env.Client.Create(ctx, bundle))
	bundleController := &spiceboxsession.Reconciler{Client: env.Client, Scheme: env.Scheme, Runtimes: runtimes, AuditMemory: signed}
	holdPoll(t, ctx, 15*time.Second, func() (bool, error) {
		_, err := bundleController.Reconcile(ctx, holdRequest(bundle))
		if err != nil {
			return false, err
		}
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(bundle), bundle); err != nil {
			return false, err
		}
		return apimeta.IsStatusConditionTrue(bundle.Status.Conditions, api.SpiceboxSessionConditionReady), nil
	})
	require.NotNil(t, bundle.Status.ResolvedClass)
	require.Nil(t, bundle.Status.Sandbox)
	return owner, ac, ch, bundle
}
