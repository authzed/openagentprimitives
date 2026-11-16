//go:build integration && desktopvm && darwin && arm64 && cgo

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	authzedv1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/authzed/grpcutil"
	lifecyclecore "github.com/authzed/openagentprimitives/pkg/agent/session/lifecycle"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	az "github.com/authzed/openagentprimitives/pkg/authz/spicedb"
	authzschema "github.com/authzed/openagentprimitives/pkg/authz/spicedb/schema"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories/sessionrelease"
	"github.com/authzed/openagentprimitives/pkg/channels/channelsd/pipeline"
	"github.com/authzed/openagentprimitives/pkg/controllers/sessionhold"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/controllers/toolcall"
	"github.com/authzed/openagentprimitives/pkg/memory"
	lifecyclekind "github.com/authzed/openagentprimitives/pkg/memory/kinds/lifecycle"
	"github.com/authzed/openagentprimitives/pkg/memory/provenance"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	desktopkind "github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/desktopvm"
	toolspecregistry "github.com/authzed/openagentprimitives/pkg/tools/toolspec/registry"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"io"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const holdExecutionDir = "/private/tmp/oap-relay-reuse-1107-ocjyvjbd/oap.app/Contents/Resources/execution"
const holdWorkerHash = "26c67b2a80b26403c603523ffa66e71662e57397997fc1d4587933c971d6c69d"
const holdImageHash = "a6d2da1e8e6555dee7d94d55b34a2d5b698851796f6151c6e902e2bd06b7c5e7"
const holdCatalogHash = "64a756070d8c3eacee812478af54a6855fc5158727eb3f4a6870117049838617"
const holdName = "native-sessionhold"

type holdExecutionBundle struct{ Directory, WorkerSHA256, ImageSHA256, CatalogSHA256 string }

func parseHoldExecutionBundle(lookup func(string) (string, bool)) (holdExecutionBundle, error) {
	keys := []string{"OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", "OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", "OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256", "OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256"}
	values := [4]string{}
	present := 0
	for i, key := range keys {
		v, ok := lookup(key)
		values[i] = v
		if ok {
			present++
		}
	}
	if present == 0 {
		return holdExecutionBundle{holdExecutionDir, holdWorkerHash, holdImageHash, holdCatalogHash}, nil
	}
	b := holdExecutionBundle{values[0], values[1], values[2], values[3]}
	if present != 4 {
		return b, fmt.Errorf("diagnostic execution bundle requires complete explicit SHA256 pin group")
	}
	if !filepath.IsAbs(b.Directory) || filepath.Clean(b.Directory) != b.Directory {
		return b, fmt.Errorf("diagnostic execution bundle requires absolute clean directory")
	}
	digest := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, pin := range []string{b.WorkerSHA256, b.ImageSHA256, b.CatalogSHA256} {
		if !digest.MatchString(pin) {
			return b, fmt.Errorf("diagnostic execution bundle requires complete explicit SHA256 pin group")
		}
	}
	return b, nil
}

// Evidence contains only synthetic resource and birth identities and observations.
// Private keys, grants, raw protocol frames and arbitrary output are never saved.
type nativeHoldEvidence struct {
	Credential                   *nativeCredentialEvidence `json:",omitempty"`
	Transport                    native.TransportObservation
	GuestStartup                 native.GuestStartupObservation
	Ensure                       holdOperationObservation
	Guest                        holdOperationObservation
	Stream                       holdStreamObservation
	RevocationOverflow           bool
	Call                         holdCallObservation
	PreholdAt                    time.Time
	RemainingOriginalAbsolute    time.Duration
	PreholdState                 host.State
	PreholdError                 string
	BirthObserved                bool
	BirthObservationError        string
	ReconcileError               string
	OwnershipDirectory           string
	GuestStorageAbsentObserved   bool
	AllActorBirthsAbsentObserved bool
	Root                         string
	ToolCallUID                  types.UID
	Attempt                      string
	Handle                       host.Handle
	Birth                        native.AcceptanceDomain
	AbsoluteDeadline             time.Time
	GuestDispatch                time.Time
	HoldRequest                  time.Time
	HoldCreated                  time.Time
	HoldObserved                 time.Time
	RenewalDenied                time.Time
	RevocationObserved           time.Time
	PhysicalAbsent               time.Time
	CleanupObserved              time.Time
	Released                     time.Time
	WitnessObserved              time.Time
	RequestToPhysicalAbsent      time.Duration
	RequestToRevocation          time.Duration
	OpensBeforeHold              int64
	OpensAfterRelease            int64
	SnapshotContainment          string
	RenewalDenialReason          string
	PostHoldChallengeDenial      string
	GuardStopReason              string
	ChallengeCaptured            time.Time
	HoldCreateElapsed            time.Duration
	HoldObservationElapsed       time.Duration
	RenewalDenialElapsed         time.Duration
	CleanupElapsed               time.Duration
	DeliveredRevocationAt        time.Time
	DeliveredRevocationElapsed   time.Duration
	RevocationCalls              []holdRevokeObservation
}

// Cleanup removes the owned proxy/files. Preserve the last fixed evidence when
// subsequent observation is pending or unavailable, with that status separate.
func (e *nativeHoldEvidence) retainDiagnostics(transport native.TransportObservation, guest native.GuestStartupObservation) {
	if transport.Snapshot.Version != 1 {
		transport.Snapshot = e.Transport.Snapshot
	}
	if transport.Snapshot.HostStartup.Version != 1 {
		transport.Snapshot.HostStartup = e.Transport.Snapshot.HostStartup
	}
	// Console capture only appends until its cap. A fallback must keep the
	// complete payload and its original successful-read timestamp coherent.
	// Missing-proxy teardown has no timestamp, including after an empty read.
	missingRead := (guest.Pending || guest.Unavailable) && guest.LastSuccessfulReadUnixNano == 0 && e.GuestStartup.LastSuccessfulReadUnixNano != 0
	if missingRead || guest.ConsoleBytes < e.GuestStartup.ConsoleBytes || guest.Count < e.GuestStartup.Count || guest.ProgressCount < e.GuestStartup.ProgressCount {
		pending, unavailable := guest.Pending, guest.Unavailable
		dropped, progressDropped := guest.Dropped, guest.ProgressDropped
		guest = e.GuestStartup
		guest.Pending, guest.Unavailable = pending, unavailable
		guest.Dropped = guest.Dropped || dropped
		guest.ProgressDropped = guest.ProgressDropped || progressDropped
	}
	e.Transport = transport
	e.GuestStartup = guest
}

// Embeds the actual runtime constructed from provisioned Secrets. Ensure and
// Revoke are observed and forwarded unchanged, with no lock across real calls.
// Every Revoke result is recorded; only a nil result is delivery.
type holdObservedRuntime struct {
	*desktopkind.Runtime
	mu             sync.Mutex
	calls          []holdRevokeObservation
	overflow       bool
	reconcileError string
	ensure         holdOperationObservation
}
type holdRevokeObservation struct {
	Before time.Time
	After  time.Time
	Reason string
	Error  string
}

func (r *holdObservedRuntime) Revoke(ctx context.Context, h sandboxkinds.Handle, req sandboxkinds.RevocationRequest) error {
	before := time.Now()
	err := r.Runtime.Revoke(ctx, h, req)
	observation := holdRevokeObservation{Before: before, After: time.Now(), Reason: holdDiagnostic(req.Reason)}
	if err != nil {
		observation.Error = holdDiagnostic(err.Error())
	}
	r.mu.Lock()
	if len(r.calls) < 64 {
		r.calls = append(r.calls, observation)
	} else {
		r.overflow = true
	}
	r.mu.Unlock()
	return err
}
func (r *holdObservedRuntime) observations() ([]holdRevokeObservation, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]holdRevokeObservation(nil), r.calls...), r.overflow
}

func (r *holdObservedRuntime) EnsureInvocation(ctx context.Context, req sandboxkinds.InvocationRequest) (sandboxkinds.Handle, error) {
	operation := holdStartedOperation(ctx, req.AbsoluteDeadline)
	r.mu.Lock()
	r.ensure = operation
	r.mu.Unlock()
	h, err := r.Runtime.EnsureInvocation(ctx, req)
	operation.finished(err)
	r.mu.Lock()
	r.ensure = operation
	r.mu.Unlock()
	return h, err
}
func (r *holdObservedRuntime) ensureSnapshot() holdOperationObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensure
}

func (r *holdObservedRuntime) recordReconcileError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reconcileError = holdDiagnostic(err.Error())
}
func (r *holdObservedRuntime) reconcileFailure() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reconcileError
}

// This wrapper observes every REAL provider opening; it never enforces an Open
// count or substitutes fake readiness, supervisor, cleanup, or ownership.
type holdObservedProvider struct {
	*native.Provider
	opens        atomic.Int64
	guestStreams atomic.Int64
	mu           sync.Mutex
	tap          *holdReadTap
	guest        holdOperationObservation
	absolute     time.Time
}

func (p *holdObservedProvider) Open(ctx context.Context, s host.WorkerSpec) (host.SupervisorClient, error) {
	p.opens.Add(1)
	p.mu.Lock()
	p.absolute = s.AbsoluteExpiry
	p.mu.Unlock()
	return p.Provider.Open(ctx, s)
}
func (p *holdObservedProvider) Guest(ctx context.Context, o host.Ownership) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	absolute := p.absolute
	p.mu.Unlock()
	operation := holdStartedOperation(ctx, absolute)
	p.mu.Lock()
	p.guest = operation
	p.mu.Unlock()
	c, err := p.Provider.Guest(ctx, o)
	operation.finished(err)
	p.mu.Lock()
	p.guest = operation
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	p.guestStreams.Add(1)
	tap := &holdReadTap{ReadWriteCloser: c}
	p.mu.Lock()
	p.tap = tap
	p.mu.Unlock()
	return tap, nil
}
func (p *holdObservedProvider) progress() (holdOperationObservation, holdStreamObservation) {
	p.mu.Lock()
	operation, tap := p.guest, p.tap
	p.mu.Unlock()
	if tap == nil {
		return operation, holdStreamObservation{}
	}
	return operation, tap.snapshot()
}
func (p *holdObservedProvider) dispatchAt() time.Time {
	p.mu.Lock()
	tap := p.tap
	p.mu.Unlock()
	if tap == nil {
		return time.Time{}
	}
	return tap.at()
}

type holdPublished struct {
	mu        sync.Mutex
	envelopes []channelevents.Envelope
}

func (p *holdPublished) Publish(_ string, data []byte) error {
	var e channelevents.Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return err
	}
	return p.record(e)
}
func (p *holdPublished) record(e channelevents.Envelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.envelopes = append(p.envelopes, e)
	return nil
}

type holdRevokeRecorder struct{ published *holdPublished }

func (p holdRevokeRecorder) Publish(_ context.Context, e channelevents.Envelope) error {
	return p.published.record(e)
}
func (p *holdPublished) snapshot() []channelevents.Envelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]channelevents.Envelope(nil), p.envelopes...)
}

// startHoldStanding uses an explicitly supplied hash-pinned real SpiceDB
// binary, copied to the owned root before execution. UDS parent permissions and
// a synthetic PSK bind endpoint ownership. Every other listener and telemetry
// are explicitly disabled. No inherited environment, shared server or Docker.
func startHoldStanding(t *testing.T, root string, inputs holdNativeInputs) *az.Client {
	return startNativeStanding(t, root, inputs, nativeFixtureLegacyHold)
}
func startNativeStanding(t *testing.T, root string, inputs holdNativeInputs, scenario nativeFixtureScenario) *az.Client {
	t.Helper()
	binary := inputs.SpiceDBBinary
	require.True(t, filepath.IsAbs(binary), "explicit reviewed SpiceDB binary required")
	pinned := inputs.SpiceDBSHA256
	decoded, err := hex.DecodeString(pinned)
	require.NoError(t, err)
	require.Len(t, decoded, sha256.Size, "explicit reviewed pin required")
	st, err := os.Lstat(binary)
	require.NoError(t, err)
	require.True(t, st.Mode().IsRegular())
	source, err := os.Open(binary)
	require.NoError(t, err)
	ownedBinary := filepath.Join(root, "spicedb")
	out, err := os.OpenFile(ownedBinary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	require.NoError(t, err)
	_, copyErr := io.Copy(out, source)
	require.NoError(t, errors.Join(copyErr, out.Close(), source.Close()))
	holdFileHash(t, ownedBinary, pinned)
	socketDir := filepath.Join(root, "az")
	require.NoError(t, os.Mkdir(socketDir, 0700))
	socket := filepath.Join(socketDir, "s")
	require.Less(t, len(socket), 100)
	tokenBytes := make([]byte, 32)
	_, err = rand.Read(tokenBytes)
	require.NoError(t, err)
	token := hex.EncodeToString(tokenBytes)
	budget, err := nativeScenarioBudget(scenario)
	require.NoError(t, err)
	serviceCtx, serviceCancel := context.WithTimeout(context.Background(), budget)
	t.Cleanup(serviceCancel)
	cmd := osexec.CommandContext(serviceCtx, ownedBinary, "serve", "--grpc-network=unix", "--grpc-addr="+socket, "--grpc-enabled=true", "--http-enabled=false", "--dispatch-cluster-enabled=false", "--metrics-enabled=false", "--telemetry-endpoint=", "--datastore-engine=memory", "--skip-release-check=true", "--grpc-shutdown-grace-period=5s")
	cmd.Dir = socketDir // DefaultPreRunE loads spicedb.env relative to cwd; never inherit the checkout.
	cmd.Env = []string{"SPICEDB_GRPC_PRESHARED_KEY=" + token, "GOMAXPROCS=2"}
	// Discard service output rather than retaining anything that could include
	// authentication material. Readiness/failure is independently checked by API.
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	var exitErr error
	go func() { exitErr = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		select {
		case <-exited:
			require.NoError(t, exitErr, "owned SpiceDB exited before cleanup")
			return
		default:
		}
		signalErr := cmd.Process.Signal(syscall.SIGINT)
		if signalErr != nil && !errors.Is(signalErr, os.ErrProcessDone) {
			t.Errorf("owned SpiceDB interrupt: %v", signalErr)
		}
		select {
		case <-exited:
			require.NoError(t, exitErr, "owned SpiceDB shutdown")
		case <-time.After(10 * time.Second):
			killErr := cmd.Process.Kill()
			if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				t.Errorf("owned SpiceDB kill: %v", killErr)
			}
			select {
			case <-exited:
				t.Errorf("owned SpiceDB required forced kill: %v", exitErr)
			case <-time.After(5 * time.Second):
				t.Error("owned SpiceDB wait timed out")
			}
		}
	})
	endpoint := "unix://" + socket
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()), grpcutil.WithInsecureBearerToken(token))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	schema := authzedv1.NewSchemaServiceClient(conn)
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	_, err = schema.WriteSchema(ctx, &authzedv1.WriteSchemaRequest{Schema: authzschema.Schema}, grpc.WaitForReady(true))
	require.NoError(t, err)
	actual, err := schema.ReadSchema(ctx, &authzedv1.ReadSchemaRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, actual.SchemaText)
	azClient, err := az.NewClient(endpoint, token, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, azClient.Close()) })
	return azClient
}

func holdRequest(o client.Object) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(o)}
}
func holdPoll(t *testing.T, ctx context.Context, budget time.Duration, f func() (bool, error)) {
	t.Helper()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := f()
		require.NoError(t, err)
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-timer.C:
			t.Fatal("native SessionHold evidence deadline")
		case <-ticker.C:
		}
	}
}

var errHoldRecordPending = errors.New("owned invocation journal not yet present")

func holdReadRecord(journal string, uid types.UID) (host.Record, error) {
	entries, err := os.ReadDir(journal)
	if err != nil {
		return host.Record{}, err
	}
	var found []host.Record
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(journal, e.Name()))
		if err != nil {
			return host.Record{}, err
		}
		var r host.Record
		if err := json.Unmarshal(data, &r); err != nil {
			return r, err
		}
		if r.Scope.ToolCallUID == string(uid) {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		if len(found) == 0 {
			return host.Record{}, errHoldRecordPending
		}
		return host.Record{}, fmt.Errorf("expected exactly one owned call journal record, got %d", len(found))
	}
	if found[0].Ownership.Directory != filepath.Join(journal+"-guests", string(found[0].Ownership.Handle)) {
		return host.Record{}, fmt.Errorf("journal ownership directory is outside the exact owned handle domain")
	}
	return found[0], nil
}
func holdFileHash(t *testing.T, path, want string) []byte {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	h := sha256.New()
	_, err = io.Copy(h, f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, want, hex.EncodeToString(h.Sum(nil)), path)
	return h.Sum(nil)
}

func TestNativeSessionHoldAuthorizedRelease(t *testing.T) {
	inputs, enabled, err := holdNativePreflight(os.LookupEnv)
	require.NoError(t, err)
	if !enabled {
		t.Skip("native SessionHold is unconfigured; explicit complete inputs and independent source/artifact review required")
	}
	execution, err := parseHoldExecutionBundle(os.LookupEnv)
	require.NoError(t, err)
	runNativeExecutionFixture(t, inputs, execution, "")
}

// This shared setup preserves the qualified hold path; credential cases branch
// only after its genuine guest marker, full birth, immutable budget and challenge.
func runNativeExecutionFixture(t *testing.T, inputs holdNativeInputs, execution holdExecutionBundle, credentialKind string) {
	t.Helper()
	fixture := newNativeExecutionFixture(t, inputs, execution, nativeFixtureLegacyHold, credentialKind)
	defer fixture.save()
	defer fixture.cancel()
	ctx, env, bootstrap := fixture.ctx, fixture.env, fixture.bootstrap
	bundle := fixture.bundle
	broker, observed, runtimeObservation := fixture.broker, fixture.observed, fixture.runtime
	rt, callController, sessionController := fixture.rt, fixture.callController, fixture.sessionController
	owner, signed, standing, published, keys := fixture.owner, fixture.signed, fixture.standing, fixture.published, fixture.keys
	evidence, journal, captureRecord, save := fixture.evidence, fixture.journal, fixture.captureRecord, fixture.save
	var err error
	ownerRef := metav1.OwnerReference{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: owner.Name, UID: owner.UID}
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: holdName, Namespace: "default", OwnerReferences: []metav1.OwnerReference{ownerRef}}, Spec: api.ToolCallSpec{Session: bundle.Name, Tool: holdName, Args: []string{"busy"}, Timeout: metav1.Duration{Duration: 180 * time.Second}}}
	require.NoError(t, env.Client.Create(ctx, tc))
	evidence.ToolCallUID = tc.UID
	req := holdRequest(tc)
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	reconcileDone := make(chan error, 1)
	go func() {
		for {
			_, err := callController.Reconcile(reconcileCtx, req)
			if err != nil {
				runtimeObservation.recordReconcileError(err)
				reconcileDone <- err
				return
			}
			select {
			case <-reconcileCtx.Done():
				reconcileDone <- nil
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	var reconcileRetired sync.Once
	retireReconcile := func() {
		reconcileRetired.Do(func() {
			stopReconcile()
			select {
			case err := <-reconcileDone:
				if !errors.Is(err, context.Canceled) {
					require.NoError(t, err)
				}
			case <-time.After(20 * time.Second):
				t.Error("ToolCall reconcile did not retire")
			}
		})
	}
	t.Cleanup(retireReconcile)

	var live host.Record
	var lastProgressSave time.Time
	birthAttempted := false
	holdPoll(t, ctx, 90*time.Second, func() (bool, error) {
		if err := env.Client.Get(ctx, req.NamespacedName, tc); err != nil {
			evidence.PreholdError = holdDiagnostic(err.Error())
			save()
			return false, err
		}
		priorDirectory := evidence.OwnershipDirectory
		var record *host.Record
		r, recordErr := holdReadRecord(journal, tc.UID)
		if recordErr == nil {
			record = &r
			captureRecord(r)
			evidence.PreholdState = r.State
			evidence.PreholdState.Error = holdDiagnostic(r.State.Error)
		} else if !errors.Is(recordErr, errHoldRecordPending) {
			evidence.PreholdError = holdDiagnostic(recordErr.Error())
			save()
			return false, recordErr
		}
		observation, terminalErr := holdObserveCall(tc, record)
		evidence.Call = observation
		if !observation.AbsoluteDeadline.IsZero() {
			evidence.AbsoluteDeadline = observation.AbsoluteDeadline
			evidence.RemainingOriginalAbsolute = time.Until(observation.AbsoluteDeadline)
		}
		evidence.PreholdAt = time.Now()
		evidence.GuestDispatch = observed.dispatchAt()
		evidence.OpensBeforeHold = observed.opens.Load()
		if terminalErr == nil && runtimeObservation.reconcileFailure() != "" {
			terminalErr = fmt.Errorf("public ToolCall reconcile failed: %s", runtimeObservation.reconcileFailure())
		}
		if terminalErr != nil {
			evidence.PreholdError = holdDiagnostic(terminalErr.Error())
			save()
			return false, terminalErr
		}
		// Capture a real full birth once physical Ready is observed, independently
		// of guest readiness. Qualification below still rechecks the live domain.
		if record != nil && r.State.Phase == host.Ready && !r.State.Revoked && !birthAttempted {
			birthAttempted = true
			birth, err := native.AcceptanceObserveDomain(ctx, r.Ownership)
			if err == nil {
				evidence.Birth = birth
				evidence.BirthObserved = true
			} else {
				evidence.BirthObservationError = holdDiagnostic(err.Error())
			}
			save()
			lastProgressSave = time.Now()
		}
		if priorDirectory != evidence.OwnershipDirectory || time.Since(lastProgressSave) >= time.Second {
			save()
			lastProgressSave = time.Now()
		}
		if tc.Status.Execution == nil || tc.Status.Execution.Sandbox == nil || observed.dispatchAt().IsZero() {
			return false, nil
		}
		if record == nil {
			return false, fmt.Errorf("guest marker has no owned journal record")
		}
		st, err := broker.Status(ctx, r.Ownership.Handle)
		if err != nil {
			return false, err
		}
		if st.Phase != host.Ready || st.Revoked || st.ObservationFailed || len(r.DispatchIDs) != 1 {
			return false, fmt.Errorf("dispatch lacks live Ready/unrevoked host evidence: %+v", st)
		}
		birth, err := native.AcceptanceObserveDomain(ctx, r.Ownership)
		if err != nil {
			return false, err
		}
		live = r
		evidence.Birth = birth
		evidence.BirthObserved = true
		save()
		return true, nil
	})

	evidence.Attempt = tc.Status.Execution.AttemptID
	evidence.Handle = live.Ownership.Handle
	evidence.OwnershipDirectory = live.Ownership.Directory
	evidence.AbsoluteDeadline = tc.Status.Execution.AbsoluteDeadline.Time
	evidence.GuestDispatch = observed.dispatchAt()
	evidence.OpensBeforeHold = observed.opens.Load()
	require.EqualValues(t, 1, evidence.OpensBeforeHold)
	require.Equal(t, tc.Status.Execution.AttemptID, live.Scope.AttemptID)
	require.Equal(t, tc.Status.Execution.AbsoluteDeadline.Time, live.AbsoluteExpiry)
	require.Greater(t, time.Until(live.AbsoluteExpiry), 30*time.Second, "must test hold, not an already-expiring attempt")
	require.Contains(t, tc.Finalizers, api.FinalizerToolCall)
	leaseRT, ok := rt.(toolcall.ExecutionLeaseRuntime)
	require.True(t, ok)
	challenge, err := leaseRT.ExecutionChallenge(ctx, sandboxkinds.HandleFromStatus(tc.Status.Execution.Sandbox), live.Scope, live.AbsoluteExpiry)
	require.NoError(t, err)
	evidence.ChallengeCaptured = time.Now()
	require.Equal(t, live.Scope, challenge.Scope)
	require.Equal(t, live.AbsoluteExpiry, challenge.AbsoluteExpiry)
	require.NotEmpty(t, challenge.Nonce)
	require.Greater(t, time.Until(challenge.AbsoluteExpiry), 30*time.Second)
	if credentialKind != "" {
		runNativeCredentialWithdrawal(t, &nativeCredentialFixture{ctx: ctx, env: env, bootstrap: bootstrap, callController: callController, runtime: runtimeObservation, broker: broker, journal: journal, live: live, tc: tc, req: req, observed: observed, evidence: evidence, save: save, retire: retireReconcile, challenge: challenge})
		return
	}
	// This is the monotonic origin, immediately before the actual API write.
	hold := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: holdName, Namespace: "default"}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Namespace: owner.Namespace, Name: owner.Name}, Reason: "constant credential-free native containment qualification", Source: "manual"}}
	requestAt := time.Now()
	evidence.HoldRequest = requestAt
	require.NoError(t, env.Client.Create(ctx, hold))
	evidence.HoldCreated = time.Now()
	evidence.HoldCreateElapsed = time.Since(requestAt)
	require.Empty(t, hold.Status.Phase)
	require.Empty(t, hold.Status.InteractionRef)
	_, err = callController.RenewExecutionLease(ctx, req.NamespacedName, challenge)
	require.Error(t, err, "fresh production issuance after actual hold must deny unchanged host challenge")
	evidence.RenewalDenied = time.Now()
	evidence.RenewalDenialElapsed = time.Since(requestAt)
	evidence.RenewalDenialReason = err.Error()
	var executionLease api.SandboxExecutionLease
	require.NoError(t, env.Client.Get(ctx, client.ObjectKey{Namespace: bootstrap.AuthorityKey().Namespace, Name: executionlease.LeaseName(live.Scope)}, &executionLease))
	require.True(t, executionLease.Status.Revoked)
	require.Contains(t, executionLease.Status.Reason, "SessionHold")

	require.True(t, strings.Contains(err.Error(), "held by SessionHold") || strings.Contains(err.Error(), "execution attempt ended or revoked"), "must deny fresh standing, not scope/expiry/transport: %v", err)
	_, postChallengeErr := leaseRT.ExecutionChallenge(ctx, sandboxkinds.HandleFromStatus(tc.Status.Execution.Sandbox), live.Scope, live.AbsoluteExpiry)
	if postChallengeErr != nil {
		evidence.PostHoldChallengeDenial = postChallengeErr.Error()
	}

	bound := executionlease.MaxValidity + host.StopAllowance
	require.Equal(t, 15*time.Second, bound)
	holdPoll(t, ctx, time.Until(requestAt.Add(bound)), func() (bool, error) {
		st, err := broker.Status(ctx, live.Ownership.Handle)
		if err != nil {
			return false, err
		}
		if st.Revoked && !st.ObservationFailed && evidence.RevocationObserved.IsZero() {
			evidence.RevocationObserved = time.Now()
			evidence.RequestToRevocation = time.Since(requestAt)
		}
		absent, err := native.AcceptanceProcessAbsent(evidence.Birth.Physical)
		if err != nil {
			return false, err
		}
		if absent {
			evidence.PhysicalAbsent = time.Now()
			evidence.RequestToPhysicalAbsent = time.Since(requestAt)
		}
		return absent, nil
	})
	require.LessOrEqual(t, evidence.RequestToPhysicalAbsent, bound)
	require.False(t, evidence.RevocationObserved.IsZero(), "real runtime revocation observation required")
	holdPoll(t, ctx, 30*time.Second, func() (bool, error) {
		if err := env.Client.Get(ctx, req.NamespacedName, tc); err != nil {
			return false, err
		}
		return tc.Status.Execution != nil && tc.Status.Execution.CleanupCompletedAt != nil, nil
	})
	evidence.CleanupObserved = time.Now()
	evidence.CleanupElapsed = time.Since(requestAt)
	retireReconcile()
	require.NotNil(t, tc.Status.Execution.StopRequestedAt)
	for _, typ := range []string{api.ToolCallConditionExecutionRevoked, api.ToolCallConditionExecutionTerminated, api.ToolCallConditionExecutionCleanupComplete} {
		cond := apimeta.FindStatusCondition(tc.Status.Conditions, typ)
		require.NotNil(t, cond)
		require.Equal(t, metav1.ConditionTrue, cond.Status)
		require.Equal(t, "HostConfirmed", cond.Reason)
	}
	require.Equal(t, "complete", tc.Status.Execution.CleanupState)
	calls, overflow := runtimeObservation.observations()
	require.False(t, overflow)
	evidence.RevocationCalls = calls
	delivered := false
	for _, call := range calls {
		if call.Error == "" && strings.Contains(call.Reason, "SessionHold") {
			delivered = true
			evidence.GuardStopReason = call.Reason
			evidence.DeliveredRevocationAt = call.After
			evidence.DeliveredRevocationElapsed = call.After.Sub(requestAt)
			break
		}
	}
	require.True(t, delivered, "actual hold-specific production runtime revocation must be delivered")

	require.NotNil(t, tc.Status.Execution.TerminatedAt)
	require.Equal(t, "acknowledged", tc.Status.Execution.RevocationState)
	require.True(t, tc.Status.Execution.CleanupCompletedAt.Time.After(tc.Status.Execution.TerminatedAt.Time) || tc.Status.Execution.CleanupCompletedAt.Equal(tc.Status.Execution.TerminatedAt))
	_, err = os.Lstat(live.Ownership.Directory)
	evidence.GuestStorageAbsentObserved = os.IsNotExist(err)
	require.True(t, os.IsNotExist(err), "owned storage must actually be absent: %v", err)
	for _, birth := range []native.ProcessIdentity{evidence.Birth.Helper, evidence.Birth.Supervisor, evidence.Birth.Physical} {
		absent, err := native.AcceptanceProcessAbsent(birth)
		require.NoError(t, err)
		require.True(t, absent)
	}
	evidence.AllActorBirthsAbsentObserved = true
	holdController := &sessionhold.Reconciler{Client: env.Client, APIReader: env.Client, Memory: signed, NATSPublish: published.Publish}
	holdPoll(t, ctx, 30*time.Second, func() (bool, error) {
		if _, err := sessionController.Reconcile(ctx, holdRequest(owner)); err != nil {
			return false, err
		}
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
			return false, err
		}
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(hold), hold); err != nil {
			return false, err
		}
		return owner.Status.Phase == api.AgentSessionPhaseHeld && hold.Status.Phase == api.SessionHoldPhaseActive, nil
	})
	evidence.HoldObserved = time.Now()
	evidence.HoldObservationElapsed = time.Since(requestAt)
	evidence.SnapshotContainment = hold.Status.Containment
	require.Contains(t, hold.Status.Containment, "snapshot FAILED")
	require.Empty(t, hold.Status.SnapshotHandle, "snapshot-unavailable path must not fabricate success")
	require.NotNil(t, hold.Status.TrippedAt)
	recordedHoldRevoke := false
	for _, envelope := range published.snapshot() {
		if envelope.Kind == channelevents.KindRevoked {
			var rev channelevents.RevokedPayload
			require.NoError(t, json.Unmarshal(envelope.Payload, &rev))
			if rev.Kind == "session-hold" && rev.Key == "default/"+owner.Name {
				recordedHoldRevoke = true
			}
		}
	}
	require.True(t, recordedHoldRevoke, "real AgentSession controller must produce hold revocation event")
	_, err = holdController.Reconcile(ctx, holdRequest(hold))
	require.NoError(t, err)
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(hold), hold))
	require.NotEmpty(t, hold.Status.InteractionRef)
	holdAuthorizeRelease(t, ctx, env.Client, standing, signed, published, hold)
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(hold), hold))
	require.True(t, hold.IsReleased())
	require.NotEmpty(t, hold.Status.ReleaseNonce)
	require.Empty(t, hold.Status.ReleaseWitnessUID)
	evidence.Released = time.Now()
	frozenAttempt := tc.Status.Execution.DeepCopy()
	for i := 0; i < 3; i++ {
		_, err := callController.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	_, err = callController.RenewExecutionLease(ctx, req.NamespacedName, challenge)
	require.Error(t, err)
	_, err = holdController.Reconcile(ctx, holdRequest(hold))
	require.NoError(t, err)
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(hold), hold))
	require.NotEmpty(t, hold.Status.ReleaseWitnessUID)
	require.NotNil(t, hold.Status.ReleasedAt)
	var witness corev1.ConfigMap
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(executionlease.ReleaseWitness(hold)), &witness))
	require.NoError(t, executionlease.ValidateReleaseWitness(hold, &witness))
	require.Equal(t, hold.Status.ReleaseWitnessUID, string(witness.UID))
	evidence.WitnessObserved = time.Now()
	// Repeated public reconciliation with an independent controller value consumes
	// durable fencing across release/witness. It cannot start a second native VM.
	restarted := *callController
	for i := 0; i < 15; i++ {
		_, err := restarted.Reconcile(ctx, req)
		require.NoError(t, err)
		require.EqualValues(t, 1, observed.opens.Load())
		absent, err := native.AcceptanceProcessAbsent(evidence.Birth.Physical)
		require.NoError(t, err)
		require.True(t, absent)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Second):
		}
	}
	require.NoError(t, env.Client.Get(ctx, req.NamespacedName, tc))
	require.Equal(t, frozenAttempt.AttemptID, tc.Status.Execution.AttemptID)
	require.Equal(t, frozenAttempt.AbsoluteDeadline, tc.Status.Execution.AbsoluteDeadline)
	require.Equal(t, frozenAttempt.Sandbox, tc.Status.Execution.Sandbox)
	require.Equal(t, "acknowledged", tc.Status.Execution.RevocationState)
	_, err = restarted.RenewExecutionLease(ctx, req.NamespacedName, challenge)
	require.Error(t, err)
	evidence.OpensAfterRelease = observed.opens.Load()
	require.EqualValues(t, 1, evidence.OpensAfterRelease)
	var pods corev1.PodList
	require.NoError(t, env.Client.List(ctx, &pods, client.InNamespace("default")))
	require.Empty(t, pods.Items, "no runner/model or ancillary pod was started")
	timeline, err := lifecyclekind.Timeline(memory.WithSystemApproval(ctx, "fixture-evidence"), signed, memory.Scope{Kind: "session", ID: "default/" + owner.Name})
	require.NoError(t, err)
	require.NotEmpty(t, timeline)
	events, err := lifecyclekind.Events(memory.WithSystemApproval(ctx, "fixture-evidence"), signed, memory.Scope{Kind: "session", ID: "default/" + owner.Name})
	require.NoError(t, err)
	settingsEvent, heldEvent := false, false
	for _, ev := range events {
		switch ev.(type) {
		case lifecyclecore.SettingsAccepted:
			settingsEvent = true
		case lifecyclecore.Held:
			heldEvent = true
		}
	}
	require.True(t, settingsEvent)
	require.True(t, heldEvent)
	allEntries, err := signed.Query(memory.WithSystemApproval(ctx, "fixture-evidence"), memory.Query{Scope: memory.Scope{Kind: "session", ID: "default/" + owner.Name}, Limit: 1000})
	require.NoError(t, err)
	require.False(t, allEntries.Truncated)
	var signedEntries []memory.Entry
	for _, entry := range allEntries.Entries {
		if memory.KindAppendOnly(entry.Kind) {
			signedEntries = append(signedEntries, entry)
		}
	}
	verify := provenance.NewVerifier(keys).VerifyChain("system:operator", signedEntries, nil)
	require.Empty(t, verify.Findings)
	require.Positive(t, verify.OK)
	// Preserve the call until the post-release fence assertion, then exercise real
	// API deletion/finalizer removal after strict host-confirmed cleanup.
	retireReconcile()
	require.Contains(t, tc.Finalizers, api.FinalizerToolCall)
	require.NoError(t, env.Client.Delete(ctx, tc))
	holdPoll(t, ctx, 10*time.Second, func() (bool, error) {
		_, err := restarted.Reconcile(ctx, req)
		if err != nil {
			return false, err
		}
		err = env.Client.Get(ctx, req.NamespacedName, &api.ToolCall{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	save()
}

func holdAPIObjects(t *testing.T, ctx context.Context, env *testenv.Env, registry *toolspecregistry.Registry, runtimes sandboxkinds.Runtimes, signed memory.Memory, standing *az.Client, execution holdExecutionBundle) (*api.AgentSession, *api.AgentClass, *api.Channel, *api.SpiceboxSession) {
	return nativeAPIObjects(t, ctx, env, registry, runtimes, signed, standing, execution, nativeFixtureLegacyHold)
}

func holdAuthorizeRelease(t *testing.T, ctx context.Context, c client.Client, standing *az.Client, signed memory.Memory, published *holdPublished, hold *api.SessionHold) {
	t.Helper()
	var card *channelevents.InteractionRequestPayload
	for _, e := range published.snapshot() {
		if e.Kind != channelevents.KindInteractionRequest {
			continue
		}
		var p channelevents.InteractionRequestPayload
		require.NoError(t, json.Unmarshal(e.Payload, &p))
		if p.Category == sessionrelease.CategoryName && p.RequestRef == hold.Status.InteractionRef {
			copy := p
			card = &copy
		}
	}
	require.NotNil(t, card, "real release card must be captured from controller production publisher")
	require.NoError(t, card.Validate())
	p := pipeline.NewPipeline(c, standing, nil, published, func(string) []string { return []string{"text", "markdown"} })
	p.Mem = signed
	pipeline.BindSessionReleaseHandler(p)
	decide := func(email string) {
		payload := channelevents.InteractionDecisionPayload{AgentSessionRef: card.AgentSessionRef, Category: card.Category, RequestRef: card.RequestRef, ActionID: "approve", Decider: channelevents.ExternalIdentity{Kind: "local", ExternalID: identity.RawExternalID(email), Email: identity.Email(email)}}
		e, err := channelevents.BuildEnvelope(card.AgentSessionRef.Namespace, card.AgentSessionRef.Name, channelevents.KindInteractionDecision, payload)
		require.NoError(t, err)
		require.NoError(t, p.HandleInteractionDecision(memory.WithSystemApproval(ctx, "fixture-production-decision"), e))
	}
	before := len(published.snapshot())
	decide("sessionhold-nonowner@example.invalid")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(hold), hold))
	require.Equal(t, api.SessionHoldPhaseActive, hold.Status.Phase)
	require.Empty(t, hold.Status.ReleaseNonce)
	rejected := false
	for _, e := range published.snapshot()[before:] {
		if e.Kind == channelevents.KindInteractionDecisionRejected {
			var r map[string]any
			require.NoError(t, json.Unmarshal(e.Payload, &r))
			if r["class"] == "not_authorized" {
				rejected = true
			}
		}
	}
	require.True(t, rejected, "real standing check must publish nonowner rejection")
	decide("sessionhold-owner@example.invalid")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(hold), hold))
	require.True(t, hold.IsReleased())
	require.NotEmpty(t, hold.Status.ReleasedBy)
}
