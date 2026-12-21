package desktopvm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	"k8s.io/apimachinery/pkg/api/resource"
)

const BridgeControlPort uint32 = 5053
const bridgeRequestLimit int64 = 1 << 20
const bridgeResponseLimit int64 = 4 << 20

var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Profile is trusted installation configuration derived from the verified
// manifest. An invocation selects its digest, never a host path or image URL.
// The first catalog has exactly one whole-VM resource profile. PID and scratch
// limits are pod vocabulary: root inside the VM is deliberately unrestricted.
// Only the API's canonical pidsLimit default (64), or unset, is accepted;
// customized pod limits fail instead of pretending to enforce them in a VM.
type Profile struct {
	Image, ManifestSHA256, Name string
	Resources                   Resources
	MaxDuration                 time.Duration
}

func (p Profile) approvedResources() Resources {
	if p.Resources.CPUs == 0 {
		return Resources{CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30}
	}
	return p.Resources
}

func (p Profile) approvedName() string {
	if p.Name == "" {
		return "offline-kind-v1"
	}
	return p.Name
}

func ValidateDesktopClass(s api.SpiceboxClassSpec) error {
	if s.EffectiveExecutionLifetime() != api.SandboxLifetimeInvocation {
		return fmt.Errorf("desktop-vm requires Invocation lifetime")
	}
	if len(s.Image) != 71 || s.Image[:7] != "sha256:" || !digestPattern.MatchString(s.Image[7:]) {
		return fmt.Errorf("desktop-vm requires a catalog image SHA256")
	}
	base := s.Resources.CPU.Cmp(resource.MustParse("2")) == 0 && s.Resources.Memory.Cmp(resource.MustParse("3Gi")) == 0 && s.Resources.EphemeralStorage.Cmp(resource.MustParse("12Gi")) == 0
	prepared := s.Resources.CPU.Cmp(resource.MustParse("8")) == 0 && s.Resources.Memory.Cmp(resource.MustParse("24Gi")) == 0 && s.Resources.EphemeralStorage.Cmp(resource.MustParse("64Gi")) == 0
	if !base && !prepared {
		return fmt.Errorf("desktop-vm requires an approved whole-VM resource profile")
	}
	if s.Resources.PidsLimit != 0 && s.Resources.PidsLimit != 64 {
		return fmt.Errorf("custom pod PID limits are unsupported; desktop-vm enforces whole-VM resources")
	}
	if s.Resources.TmpSize != nil || s.Resources.WorkSize != nil || s.Resources.CacheSize != nil || s.RuntimeClassName != nil || len(s.Toolchains) > 0 || len(s.Mounts) > 0 || len(s.PrivateVolumes) > 0 {
		return fmt.Errorf("pod mounts, scratch, runtime classes and overlays are unsupported")
	}
	if (s.Network.Mode != "" && s.Network.Mode != "none") || len(s.Network.AllowedHosts) > 0 {
		return fmt.Errorf("desktop-vm requires no external network")
	}
	if s.Sandbox.WarmPool != nil && s.Sandbox.WarmPool.Replicas != 0 {
		return fmt.Errorf("desktop-vm cannot prewarm")
	}
	// Session defaults continue to govern the enclosing bundle lifecycle, not
	// the VM lease. A caller must not mistake customized values for VM limits.
	if d := s.SessionDefaults.IdleTTL.Duration; d != 0 && d != 30*time.Minute {
		return fmt.Errorf("custom session idle TTL is unsupported for desktop-vm")
	}
	if d := s.SessionDefaults.MaxDuration.Duration; d != 0 && d != 4*time.Hour {
		return fmt.Errorf("custom session duration is unsupported for desktop-vm")
	}
	return nil
}
func ValidateDesktopInvocation(r sandboxkinds.InvocationRequest) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if err := ValidateDesktopClass(r.Class); err != nil {
		return err
	}
	spec := r.Session.Spec
	if (spec.IdleTTL != nil && spec.IdleTTL.Duration != 30*time.Minute) || (spec.MaxDuration != nil && spec.MaxDuration.Duration != 4*time.Hour) || len(r.Session.Status.ResolvedToolchains) > 0 {
		return fmt.Errorf("custom session timing and resolved toolchain overlays are unsupported for desktop-vm")
	}
	if spec.Sandbox != nil && spec.Sandbox.WarmPool != nil && spec.Sandbox.WarmPool.Replicas != 0 {
		return fmt.Errorf("desktop-vm cannot prewarm")
	}
	return nil
}
func (p Profile) Validate(r sandboxkinds.InvocationRequest) error {
	if err := ValidateDesktopInvocation(r); err != nil {
		return err
	}
	if r.Class.Image != p.Image {
		return fmt.Errorf("image not in trusted Desktop catalog")
	}
	resources := p.approvedResources()
	if r.Class.Resources.CPU.Cmp(resource.MustParse(fmt.Sprint(resources.CPUs))) != 0 || r.Class.Resources.Memory.Value() != resources.MemoryBytes || r.Class.Resources.EphemeralStorage.Value() != resources.DiskBytes {
		return fmt.Errorf("class resources differ from trusted Desktop catalog")
	}
	var config struct {
		Profile        string `json:"profile"`
		ManifestSHA256 string `json:"manifestSHA256"`
	}
	if r.Config == nil {
		return fmt.Errorf("Desktop manifest binding is required")
	}
	if err := strictJSON(bytes.NewReader(r.Config.Raw), &config); err != nil {
		return err
	}
	if config.Profile != p.approvedName() || config.ManifestSHA256 != p.ManifestSHA256 {
		return fmt.Errorf("Desktop profile/manifest mismatch")
	}
	return nil
}

type BridgeRequest struct {
	Scope      executionlease.Scope
	Handle     Handle
	Expiry     time.Time
	Invocation *sandboxkinds.InvocationRequest
	Grant      executionlease.Grant
	Revocation RevocationRequest
	Command    []string
	Env        map[string]string
	Stdin      []byte
	Path       string
}
type BridgeResponse struct {
	Handle    Handle
	State     State
	Challenge executionlease.RenewalRequest
	Result    toolsexec.Result
	Error     string
}
type BridgeConfig struct {
	Broker    *Broker
	Authority *BridgeAuthority
	Profile   Profile
}

// ownedGuestStream makes teardown idempotent even when the provider returns an
// os.File and the protocol client already closed it on a terminal error.
type ownedGuestStream struct {
	io.ReadWriteCloser
	once sync.Once
	err  error
}

func (s *ownedGuestStream) Close() error {
	s.once.Do(func() { s.err = s.ReadWriteCloser.Close() })
	return s.err
}

type guestBinding struct {
	diagnostics  *guestDiagnostics
	failureStage guestFailureStage
	once         sync.Once
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	client       *vmguest.Client
	err          error
}
type Bridge struct {
	cfg       BridgeConfig
	guests    sync.Map
	lifecycle bridgeLifecycle
}

func NewBridge(c BridgeConfig) (*Bridge, error) {
	if c.Broker == nil || c.Authority == nil || c.Authority.installation != c.Broker.cfg.InstallationID || !digestPattern.MatchString(c.Profile.ManifestSHA256) {
		return nil, fmt.Errorf("invalid trusted bridge configuration")
	}
	return &Bridge{cfg: c}, nil
}
func strictJSON(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("trailing protocol content")
	}
	return nil
}
func (b *Bridge) scope(h Handle, s executionlease.Scope) (Record, error) {
	if s.InstallationID != b.cfg.Authority.installation {
		return Record{}, fmt.Errorf("installation mismatch")
	}
	b.cfg.Broker.mu.Lock()
	defer b.cfg.Broker.mu.Unlock()
	a := b.cfg.Broker.attempts[h]
	if a == nil || a.record.Scope != s {
		return Record{}, fmt.Errorf("unknown or changed attempt ownership")
	}
	return a.record, nil
}
func (b *Bridge) boundGuest(ctx context.Context, h Handle) (*vmguest.Client, error) {
	b.cfg.Broker.mu.Lock()
	ownership := b.cfg.Broker.attempts[h].record.Ownership
	b.cfg.Broker.mu.Unlock()
	freshCtx, cancel := context.WithCancel(context.Background())
	fresh := &guestBinding{ctx: freshCtx, cancel: cancel}
	b.lifecycle.mu.Lock()
	if err := b.operationErrorLocked("/ensure"); err != nil {
		b.lifecycle.mu.Unlock()
		cancel()
		return nil, err
	}
	value, loaded := b.guests.Load(h)
	if !loaded {
		var observe func() GuestTransportDiagnostics
		if provider, ok := b.cfg.Broker.cfg.Provider.(guestTransportObserver); ok {
			observe = func() GuestTransportDiagnostics { return provider.ObserveGuestTransport(ownership) }
		}
		fresh.diagnostics = startGuestDiagnostics(freshCtx, observe)
		// Publish only a fully initialized owner; closeGuest does not take lifecycle.mu.
		b.guests.Store(h, fresh)
		value = fresh
	}
	b.lifecycle.mu.Unlock()
	if loaded {
		cancel()
	}
	entry := value.(*guestBinding)
	entry.once.Do(func() {
		entry.failureStage = guestAcquire
		stop := context.AfterFunc(ctx, entry.cancel)
		defer stop()
		provider, ok := b.cfg.Broker.cfg.Provider.(interface {
			Guest(context.Context, Ownership) (io.ReadWriteCloser, error)
		})
		if !ok {
			entry.err = fmt.Errorf("guest transport unavailable")
			return
		}
		b.cfg.Broker.mu.Lock()
		record := b.cfg.Broker.attempts[h].record
		b.cfg.Broker.mu.Unlock()
		conn, err := provider.Guest(entry.ctx, record.Ownership)
		if err != nil {
			entry.err = err
			return
		}
		if entry.ctx.Err() != nil || b.operationError("/ensure") != nil {
			entry.err = errors.Join(fmt.Errorf("guest binding canceled"), conn.Close())
			return
		}
		limits := b.cfg.Broker.cfg.Limits
		conn = &ownedGuestStream{ReadWriteCloser: conn}
		entry.failureStage = guestClient
		c, err := vmguest.NewClient(conn, string(h), vmguest.Limits{MaxFrame: vmguest.MaxFrame, MaxInputBytes: 256 << 10, MaxOutputBytes: min(limits.OutputBytes, 2<<20), MaxFileBytes: limits.FileBytes, MaxFiles: int64(limits.Files)}, vmguest.HostGates{
			BeginDispatch: func(ctx context.Context, id string) (bool, error) { return b.cfg.Broker.BeginDispatch(ctx, h, id) },
			ReserveOutput: func(ctx context.Context, n int64) error { return b.cfg.Broker.ReserveOutput(ctx, h, n) },
			ReserveFile:   func(ctx context.Context, n int64) error { return b.cfg.Broker.ReserveFile(ctx, h, n) },
		})
		if err != nil {
			entry.err = errors.Join(err, conn.Close())
			return
		}
		entry.mu.Lock()
		entry.client = c
		entry.mu.Unlock()
		context.AfterFunc(entry.ctx, func() {
			if err := c.Close(); err != nil {
				slog.Info("close revoked guest stream", "handle", h, "error", err)
			}
		})
		entry.failureStage = guestHealth
		entry.err = c.Health(entry.ctx)
	})
	if entry.err != nil {
		entry.reportFailure(entry.failureStage, entry.err)
		return nil, entry.err
	}
	if err := entry.ctx.Err(); err != nil {
		entry.reportFailure(entry.failureStage, err)
		return nil, err
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.client, nil
}
func (b *Bridge) closeGuest(h Handle) error {
	value, ok := b.guests.Load(h)
	if !ok {
		return nil
	}
	entry := value.(*guestBinding)
	entry.cancel()
	entry.diagnostics.join()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.client != nil {
		return entry.client.Close()
	}
	return nil
}

// Destroy uses trusted host/admin authority, independent of execution credentials.
// Success is physical Gone plus cleaned storage, never just a stop request ACK.
func (b *Bridge) Destroy(ctx context.Context, h Handle) error {
	destroyErr := b.cfg.Broker.Destroy(ctx, h)
	closeErr := b.closeGuest(h)
	if err := destroyErr; err != nil {
		return errors.Join(closeErr, err)
	}
	st, err := b.cfg.Broker.Status(ctx, h)
	if err != nil {
		return errors.Join(closeErr, err)
	}
	if st.Phase != Gone || st.CleanedAt.IsZero() || st.TerminatedAt.IsZero() {
		return errors.Join(closeErr, fmt.Errorf("Desktop cleanup remains unconfirmed"))
	}
	return closeErr
}
func (b *Bridge) RevokeInstallation(ctx context.Context, reason string) error {
	b.FenceInstallation()
	connections := b.cfg.Authority.latchRevocation()
	return errors.Join(b.recordRevocation(ctx, reason), closeBridgeConnections(connections))
}
func (b *Bridge) recordRevocation(ctx context.Context, reason string) error {
	observedAt := b.cfg.Broker.clock.Now().Wall
	b.cfg.Broker.installationRevoked.Store(true)
	// Initial deliveries belong to this binding and must finish before the
	// durable cleanup uses their observations. Retirement also joins them.
	if err := b.waitRevocations(ctx); err != nil {
		return err
	}
	b.cfg.Broker.mu.Lock()
	b.cfg.Broker.fault = errors.Join(b.cfg.Broker.fault, fmt.Errorf("installation execution admission revoked: %s", reason))
	records := make([]Record, 0, len(b.cfg.Broker.attempts))
	for _, a := range b.cfg.Broker.attempts {
		if a.record.State.RevokedAt.IsZero() {
			a.record.State.RevokedAt = observedAt
		}
		records = append(records, a.record)
	}
	b.cfg.Broker.mu.Unlock()
	var result error
	for _, r := range records {
		result = errors.Join(result, b.cfg.Broker.Revoke(ctx, r.Ownership.Handle, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: r.State.Generation + 1, Reason: reason}), b.closeGuest(r.Ownership.Handle))
	}
	return result
}
func (b *Bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, release, err := b.enter(r.Context())
	if err != nil {
		http.Error(w, "bridge authentication denied", http.StatusUnauthorized)
		return
	}
	defer release()
	r = r.WithContext(ctx)
	// Closing an admitted slow body makes cancellation observable to its reader;
	// release still waits for the handler to actually return.
	bodyClosed := make(chan struct{})
	stopBody := context.AfterFunc(ctx, func() {
		defer close(bodyClosed)
		// net/http Body.Close can itself wait behind a blocked network Read. A
		// deadline first unblocks that read without treating socket closure as drain.
		if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil && !errors.Is(err, http.ErrNotSupported) {
			slog.Info("interrupt retired bridge body", "error", err)
		}
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now()); err != nil && !errors.Is(err, http.ErrNotSupported) {
			slog.Info("interrupt retired bridge response", "error", err)
		}
		if err := r.Body.Close(); err != nil {
			slog.Info("close retired bridge request body", "error", err)
		}
	})
	defer func() {
		if !stopBody() {
			<-bodyClosed
		}
	}()
	if r.TLS == nil || b.cfg.Authority.Verify(*r.TLS) != nil {
		http.Error(w, "bridge authentication denied", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/put" || r.URL.Path == "/get" {
		b.file(w, r)
		return
	}
	if r.URL.Path == "/stream" {
		b.stream(w, r)
		return
	}
	var request BridgeRequest
	if err := strictJSON(http.MaxBytesReader(w, r.Body, bridgeRequestLimit), &request); err != nil {
		http.Error(w, "invalid bounded bridge request", http.StatusBadRequest)
		return
	}
	response, err := b.call(r.Context(), r.URL.Path, request)
	if err != nil {
		response.Error = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		b.transportFailure(request, err)
	}
}
func (b *Bridge) call(ctx context.Context, method string, r BridgeRequest) (out BridgeResponse, err error) {
	caller := ctx
	ctx, release, err := b.enterOperation(caller, method)
	if err != nil {
		return out, err
	}
	defer release()
	if r.Scope.InstallationID != b.cfg.Authority.installation {
		return out, fmt.Errorf("installation mismatch")
	}
	if method == "/recover" {
		if err = b.operationError(method); err != nil {
			return out, err
		}
		if b.cfg.Broker.installationRevoked.Load() {
			h := attemptHandle(r.Scope)
			original, ok := b.cfg.Broker.scopes.Load(h)
			if !ok {
				return out, errors.New(unknownStoppedRecovery)
			}
			if original != r.Scope {
				return out, fmt.Errorf("attempt identity changed")
			}
			out.Handle = h
			return out, nil
		}
		h, err := b.cfg.Broker.Recover(ctx, r.Scope)
		out.Handle = h
		return out, err
	}
	if method == "/revoke" {
		// Full immutable scope is published at reservation, before any helper can
		// run. Never wait for mutable state/journal IO to deliver physical revoke.
		scope, ok := b.cfg.Broker.scopes.Load(r.Handle)
		if !ok || scope != r.Scope {
			return out, fmt.Errorf("unknown or changed attempt ownership")
		}
		if err = b.operationError(method); err != nil {
			return out, err
		}
		if r.Revocation.OwnerUID != r.Scope.OwnerUID || r.Revocation.AttemptID != r.Scope.AttemptID {
			return out, fmt.Errorf("revocation ownership mismatch")
		}
		return out, errors.Join(b.cfg.Broker.Revoke(ctx, r.Handle, r.Revocation), b.closeGuest(r.Handle))
	}
	record, err := b.scope(r.Handle, r.Scope)
	if err != nil {
		return out, err
	}
	if method == "/exec" && !record.AbsoluteExpiry.IsZero() && !b.cfg.Broker.clock.Now().Wall.Before(record.AbsoluteExpiry) {
		return out, fmt.Errorf("attempt expired: %w", context.DeadlineExceeded)
	}
	if err = b.operationError(method); err != nil {
		return out, err
	}
	// This is the result decision point, independent of eventual socket delivery.
	// The mode mutex orders it with stop; unrelated deadlines/cancellation retain
	// their own diagnostics. Scope has already been authenticated in full.
	defer func() {
		if caller.Err() != nil {
			out = BridgeResponse{}
			err = caller.Err()
			return
		}
		if ctx.Err() != nil && context.Cause(ctx) != errBridgeFenced {
			if err == nil {
				out = BridgeResponse{}
				err = ctx.Err()
			}
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if method == "/exec" && !record.AbsoluteExpiry.IsZero() && !b.cfg.Broker.clock.Now().Wall.Before(record.AbsoluteExpiry) {
			out = BridgeResponse{}
			err = fmt.Errorf("attempt expired: %w", context.DeadlineExceeded)
			return
		}
		if decision := b.operationError(method); decision != nil {
			out = BridgeResponse{}
			err = decision
		}
	}()
	switch method {
	case "/challenge":
		out.Challenge, err = b.cfg.Broker.ExecutionChallenge(ctx, r.Handle, r.Scope, r.Expiry)
	case "/grant":
		err = b.cfg.Broker.AcceptExecutionGrant(ctx, r.Handle, r.Grant)
	case "/ensure":
		if r.Invocation == nil {
			return out, fmt.Errorf("missing invocation")
		}
		inv := r.Invocation
		if string(inv.OwnerUID) != r.Scope.OwnerUID || string(inv.ToolCallUID) != r.Scope.ToolCallUID || inv.AttemptID != r.Scope.AttemptID || inv.PolicyDigest != r.Scope.PolicyDigest {
			return out, fmt.Errorf("invocation scope mismatch")
		}
		if err = b.cfg.Profile.Validate(*inv); err != nil {
			return out, err
		}
		out.Handle, err = b.cfg.Broker.Ensure(ctx, ProvisionRequest{Scope: r.Scope, AbsoluteExpiry: inv.AbsoluteDeadline, Resources: b.cfg.Profile.approvedResources()})
		if err == nil {
			_, err = b.boundGuest(ctx, r.Handle)
		}
	case "/status":
		out.State, err = b.cfg.Broker.Status(ctx, r.Handle)
	case "/destroy":
		err = b.Destroy(ctx, r.Handle)
	case "/exec":
		st, e := b.cfg.Broker.Status(ctx, r.Handle)
		if e != nil {
			return out, e
		}
		if st.Phase != Ready || st.Revoked {
			return out, fmt.Errorf("attempt is not executable")
		}
		if record.AbsoluteExpiry.IsZero() || !b.cfg.Broker.clock.Now().Wall.Before(record.AbsoluteExpiry) {
			return out, fmt.Errorf("attempt expired: %w", context.DeadlineExceeded)
		}
		c, e := b.boundGuest(ctx, r.Handle)
		if e != nil {
			return out, e
		}
		out.Result, err = c.Exec(ctx, toolsexec.Request{Command: r.Command, Env: r.Env, Stdin: bytes.NewReader(r.Stdin)})
		if err != nil {
			if value, ok := b.guests.Load(r.Handle); ok {
				value.(*guestBinding).reportFailure(guestExec, err)
			}
		}
	default:
		err = fmt.Errorf("unknown bridge operation")
	}
	return out, err
}

func (b *Bridge) file(w http.ResponseWriter, r *http.Request) {
	caller := r.Context()
	ctx, release, entryErr := b.enterOperation(caller, r.URL.Path)
	if entryErr != nil {
		writeBridgeError(w, entryErr)
		return
	}
	defer release()
	r = r.WithContext(ctx)
	header := r.Header.Get("X-OAP-Invocation")
	if len(header) > 8000 {
		http.Error(w, "file metadata too large", http.StatusBadRequest)
		return
	}
	metadata, err := base64.RawURLEncoding.DecodeString(header)
	var req BridgeRequest
	if err != nil || strictJSON(bytes.NewReader(metadata), &req) != nil {
		http.Error(w, "invalid file metadata", http.StatusBadRequest)
		return
	}
	if _, err = b.scope(req.Handle, req.Scope); err != nil {
		http.Error(w, "file ownership denied", http.StatusForbidden)
		return
	}
	if err = b.operationError(r.URL.Path); err != nil {
		writeBridgeError(w, err)
		return
	}
	state, err := b.cfg.Broker.Status(r.Context(), req.Handle)
	if err != nil || state.Phase != Ready || state.Revoked {
		http.Error(w, "attempt unavailable", http.StatusForbidden)
		return
	}
	guest, err := b.boundGuest(r.Context(), req.Handle)
	if err != nil {
		http.Error(w, "guest unavailable", http.StatusServiceUnavailable)
		return
	}
	limit := guest.MaxBufferedFileBytes()
	var data []byte
	if r.URL.Path == "/put" {
		data, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err == nil {
			err = b.operationError(r.URL.Path)
		}
		if err == nil {
			err = guest.PutFile(r.Context(), req.Path, data)
		}
		data = nil
	} else {
		data, err = guest.GetFile(r.Context(), req.Path)
	}
	if caller.Err() == nil {
		if decision := b.operationError(r.URL.Path); decision != nil {
			writeBridgeError(w, decision)
			return
		}
	}
	if err != nil {
		http.Error(w, "bounded guest file transfer failed", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if _, err = w.Write(data); err != nil {
		b.transportFailure(req, err)
	}
}

func (b *Bridge) transportFailure(req BridgeRequest, err error) {
	if req.Handle == "" {
		return
	}
	if _, ownershipErr := b.scope(req.Handle, req.Scope); ownershipErr != nil {
		slog.Info("Desktop bridge denied response lost", "error", errors.Join(err, ownershipErr))
		return
	}
	revokeErr := b.cfg.Broker.Revoke(context.Background(), req.Handle, RevocationRequest{OwnerUID: req.Scope.OwnerUID, AttemptID: req.Scope.AttemptID, Reason: "bridge response lost"})
	closeErr := b.closeGuest(req.Handle)
	slog.Error("Desktop execution bridge response failed", "handle", req.Handle, "error", errors.Join(err, revokeErr, closeErr))
}

// CleanupAll is trusted local authority, independent of transport credentials.
// A successful return proves every recorded domain Gone with physical/cleanup
// evidence. It retains attempt tombstones; reset can never resume old attempts.
func (b *Bridge) CleanupAll(ctx context.Context) error {
	b.cfg.Broker.mu.Lock()
	handles := make([]Handle, 0, len(b.cfg.Broker.attempts))
	for h := range b.cfg.Broker.attempts {
		handles = append(handles, h)
	}
	b.cfg.Broker.mu.Unlock()
	var result error
	for _, h := range handles {
		result = errors.Join(result, b.Destroy(ctx, h))
	}
	return result
}

func writeBridgeError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	// The file protocol uses success bodies as raw bytes, so a JSON denial must
	// also carry a failing status for the existing file client.
	w.WriteHeader(http.StatusForbidden)
	if encodeErr := json.NewEncoder(w).Encode(BridgeResponse{Error: err.Error()}); encodeErr != nil {
		slog.Info("bridge denial response closed", "error", encodeErr)
	}
}
