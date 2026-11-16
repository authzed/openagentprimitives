package desktopvm

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/google/uuid"
)

type attempt struct {
	destroyMu  sync.Mutex
	slot       bool
	record     Record
	supervisor SupervisorClient
	parent     *os.File
	queued     bool
}
type Broker struct {
	mu       sync.Mutex
	cfg      Config
	clock    Clock
	journal  *journal
	attempts map[Handle]*attempt
	// live permits immediate revocation independent of the journal/state lock.
	installationRevoked atomic.Bool
	live                sync.Map
	// scopes publishes immutable full ownership independently of journal contention.
	scopes sync.Map
	slots  chan struct{}
	closed bool
	fault  error
}

func attemptHandle(s executionlease.Scope) Handle {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q/%q", s.ToolCallUID, s.AttemptID)))
	return Handle(hex.EncodeToString(sum[:]))
}
func NewBroker(cfg Config) (*Broker, error) {
	if cfg.InstallationID == "" || len(cfg.PublicKey) != ed25519.PublicKeySize || cfg.Provider == nil {
		return nil, fmt.Errorf("trusted installation, verification key and containment provider required")
	}
	if err := cfg.Limits.validate(); err != nil {
		return nil, err
	}
	if cfg.Limits.MaxConcurrent == 0 {
		cfg.Limits.MaxConcurrent = 1
	}
	if cfg.Clock == nil {
		cfg.Clock = systemClock{origin: time.Now()}
	}
	cfg.PublicKey = append(ed25519.PublicKey(nil), cfg.PublicKey...)
	j, err := openJournal(cfg.Directory)
	if err != nil {
		return nil, err
	}
	b := &Broker{cfg: cfg, clock: cfg.Clock, journal: j, attempts: map[Handle]*attempt{}, slots: make(chan struct{}, cfg.Limits.MaxConcurrent)}
	records, loadErr := j.load(cfg.Limits.MaxRecords)
	for _, r := range records {
		// Restart always fences old attempts, including reserved/unissued attempts.
		r.State.Revoked = true
		if r.State.RevokedAt.IsZero() {
			r.State.RevokedAt = b.clock.Now().Wall
		}
		if r.State.Phase != Gone {
			ctx, cancel := context.WithTimeout(context.Background(), StopAllowance)
			err := cfg.Provider.Reap(ctx, r.Ownership)
			cancel()
			if err != nil {
				r.State.Phase = Failed
				r.State.Error = err.Error()
				loadErr = errors.Join(loadErr, err)
			} else {
				r.State.Phase = Terminated
				r.State.TerminatedAt = b.clock.Now().Wall
				if err := cfg.Provider.Cleanup(context.Background(), r.Ownership); err != nil {
					r.State.Phase = CleanupPending
					r.State.Error = err.Error()
					loadErr = errors.Join(loadErr, err)
				} else {
					r.State.Phase = Gone
					r.State.CleanedAt = b.clock.Now().Wall
					r.State.Error = ""
				}
			}
		}
		if err := j.save(r); err != nil {
			loadErr = errors.Join(loadErr, err)
		}
		b.attempts[r.Ownership.Handle] = &attempt{record: r}
		b.scopes.Store(r.Ownership.Handle, r.Scope)
	}
	if loadErr != nil {
		return nil, errors.Join(loadErr, j.close())
	}
	return b, nil
}
func (b *Broker) persist(a *attempt) error {
	if err := b.journal.save(a.record); err != nil {
		b.fault = errors.Join(b.fault, err)
		return err
	}
	return nil
}
func (b *Broker) admit() error {
	if b.installationRevoked.Load() {
		return fmt.Errorf("installation execution revoked")
	}
	if b.closed {
		return fmt.Errorf("broker closed")
	}
	for _, a := range b.attempts {
		// Physical termination permits the provider to retire its RPC during
		// storage cleanup. Existing faults and the occupied slot remain binding.
		if a.supervisorRetired() {
			continue
		}
		if a.supervisor != nil {
			st := a.supervisor.Snapshot()
			if st.Phase == Failed {
				b.fault = errors.Join(b.fault, errors.New(st.Error))
			}
		}
	}
	if b.fault != nil {
		return fmt.Errorf("admission closed: %w", b.fault)
	}
	return nil
}

// Recover reserves the stable logical handle without opening a worker or booting.
// Installation/owner/policy are compared against the original record, never hashed
// into a new key. This handle is immediately usable for revoke/destroy.
func (b *Broker) Recover(ctx context.Context, scope executionlease.Scope) (Handle, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := scope.Validate(); err != nil {
		return "", err
	}
	h := attemptHandle(scope)
	b.mu.Lock()
	defer b.mu.Unlock()
	if a, ok := b.attempts[h]; ok {
		if a.record.Scope != scope {
			return "", fmt.Errorf("attempt identity changed")
		}
		return h, nil
	}
	if err := b.admit(); err != nil {
		return "", err
	}
	if scope.InstallationID != b.cfg.InstallationID {
		return "", fmt.Errorf("installation mismatch")
	}
	if len(b.attempts) >= b.cfg.Limits.MaxRecords {
		return "", fmt.Errorf("record quota exhausted")
	}
	a := &attempt{record: Record{Version: 1, Scope: scope, Ownership: Ownership{Handle: h, Token: uuid.NewString(), Directory: filepath.Join(b.cfg.Directory+"-guests", string(h))}, State: State{Phase: Reserved}}}
	if err := b.persist(a); err != nil {
		return "", err
	}
	b.attempts[h] = a
	b.scopes.Store(h, scope)
	return h, nil
}
func (b *Broker) ExecutionChallenge(ctx context.Context, h Handle, scope executionlease.Scope, absolute time.Time) (executionlease.RenewalRequest, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.attempts[h]
	if a == nil || a.record.Scope != scope {
		return executionlease.RenewalRequest{}, fmt.Errorf("unknown or changed attempt")
	}
	if err := b.admit(); err != nil {
		return executionlease.RenewalRequest{}, err
	}
	if a.record.State.Revoked {
		return executionlease.RenewalRequest{}, fmt.Errorf("attempt revoked")
	}
	if !a.record.AbsoluteExpiry.IsZero() && !a.record.AbsoluteExpiry.Equal(absolute) {
		return executionlease.RenewalRequest{}, fmt.Errorf("absolute expiry changed")
	}
	if !absolute.After(b.clock.Now().Wall) || absolute.Sub(b.clock.Now().Wall) > b.cfg.Limits.MaxDuration {
		return executionlease.RenewalRequest{}, fmt.Errorf("invalid absolute expiry")
	}
	if a.supervisor == nil {
		a.record.AbsoluteExpiry = absolute
		if err := b.persist(a); err != nil {
			return executionlease.RenewalRequest{}, err
		}
		read, write, err := os.Pipe()
		if err != nil {
			return executionlease.RenewalRequest{}, err
		}
		spec := WorkerSpec{Ownership: a.record.Ownership, Scope: scope, AbsoluteExpiry: absolute, Limits: b.cfg.Limits, PublicKey: b.cfg.PublicKey, Parent: read}
		s, err := b.cfg.Provider.Open(ctx, spec)
		if err != nil {
			return executionlease.RenewalRequest{}, errors.Join(err, read.Close(), write.Close())
		}
		if s == nil {
			return executionlease.RenewalRequest{}, errors.Join(fmt.Errorf("nil supervisor"), read.Close(), write.Close())
		}
		a.supervisor = s
		a.parent = write
		b.live.Store(h, a)
		if b.installationRevoked.Load() {
			s.Revoke(0)
			return executionlease.RenewalRequest{}, fmt.Errorf("installation execution revoked")
		}
	}
	return a.supervisor.Challenge()
}
func (b *Broker) AcceptExecutionGrant(ctx context.Context, h Handle, g executionlease.Grant) error {
	v, ok := b.live.Load(h)
	if !ok {
		return fmt.Errorf("no host challenge")
	}
	return v.(*attempt).supervisor.Accept(ctx, g)
}
func (b *Broker) Ensure(ctx context.Context, r ProvisionRequest) (Handle, error) {
	h, err := b.Recover(ctx, r.Scope)
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	a := b.attempts[h]
	if err = b.admit(); err == nil {
		err = b.cfg.Limits.accepts(r, b.clock.Now().Wall)
	}
	if err == nil && (a.record.State.Revoked || a.supervisor == nil || !a.record.AbsoluteExpiry.Equal(r.AbsoluteExpiry)) {
		err = fmt.Errorf("missing authority or attempt revoked")
	}
	if err == nil && a.record.Resources != (Resources{}) && a.record.Resources != r.Resources {
		err = fmt.Errorf("resources changed")
	}
	if err != nil {
		b.mu.Unlock()
		return h, err
	}
	if a.record.State.Phase == Ready {
		state := a.supervisor.Snapshot()
		b.mu.Unlock()
		if state.Revoked {
			return h, fmt.Errorf("attempt revoked")
		}
		return h, nil
	}
	if a.queued || a.record.State.Phase == Starting {
		b.mu.Unlock()
		return h, fmt.Errorf("attempt already provisioning")
	}
	queued := 0
	for _, other := range b.attempts {
		if other.queued {
			queued++
		}
	}
	if queued >= b.cfg.Limits.MaxQueued {
		b.mu.Unlock()
		return h, fmt.Errorf("admission queue full")
	}
	a.queued = true
	a.record.Resources = r.Resources
	b.mu.Unlock()
	ticker := time.NewTicker(10 * time.Millisecond)
	waiting := true
	for waiting {
		select {
		case b.slots <- struct{}{}:
			waiting = false
		case <-ctx.Done():
			ticker.Stop()
			b.mu.Lock()
			a.queued = false
			b.mu.Unlock()
			return h, ctx.Err()
		case <-ticker.C:
			if a.supervisor.Snapshot().Revoked {
				ticker.Stop()
				b.mu.Lock()
				a.queued = false
				b.mu.Unlock()
				return h, fmt.Errorf("queued execution expired or revoked")
			}
		}
	}
	ticker.Stop()
	b.mu.Lock()
	a.queued = false
	a.slot = true
	if err = b.admit(); err == nil && a.record.State.Revoked {
		err = fmt.Errorf("attempt revoked")
	}
	if err == nil {
		a.record.State.Phase = Starting
		err = b.persist(a)
	}
	if err != nil {
		b.releaseSlot(a)
		b.mu.Unlock()
		return h, err
	}
	b.mu.Unlock()
	err = a.supervisor.Start(ctx, r.Resources)
	b.mu.Lock()
	if a.record.State.Phase != Gone && a.record.State.Phase != CleanupPending {
		a.observeSupervisor(b.clock.Now().Wall)
	}
	saveErr := b.persist(a)
	b.mu.Unlock()
	if saveErr != nil {
		a.supervisor.Revoke(0)
	}
	// Slot is retained until physical termination AND cleanup; uncertain cleanup
	// never makes capacity available. Destroy owns releasing it.
	if err != nil || saveErr != nil {
		a.supervisor.Revoke(0)
	}
	return h, errors.Join(err, saveErr)
}
func (b *Broker) Status(ctx context.Context, h Handle) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.attempts[h]
	if a == nil {
		return State{}, fmt.Errorf("unknown handle")
	}
	if a.supervisor != nil && a.record.State.Phase != Gone && a.record.State.Phase != CleanupPending {
		a.observeSupervisor(b.clock.Now().Wall)
		if a.record.State.Phase == Failed {
			b.fault = errors.Join(b.fault, errors.New(a.record.State.Error))
		}
		if err := b.persist(a); err != nil {
			return a.record.State, err
		}
	}
	return a.record.State, nil
}
func (b *Broker) Revoke(ctx context.Context, h Handle, r RevocationRequest) error {
	observedAt := b.clock.Now().Wall
	if v, ok := b.live.Load(h); ok {
		a := v.(*attempt)
		if a.record.Scope.OwnerUID != r.OwnerUID || a.record.Scope.AttemptID != r.AttemptID {
			return fmt.Errorf("revocation identity mismatch")
		}
		a.supervisor.Revoke(r.Generation)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.attempts[h]
	if a == nil {
		return fmt.Errorf("unknown handle")
	}
	if a.record.Scope.OwnerUID != r.OwnerUID || a.record.Scope.AttemptID != r.AttemptID {
		return fmt.Errorf("revocation identity mismatch")
	}
	prior := a.record.State
	a.record.State.Revoked = true
	if a.record.State.RevokedAt.IsZero() {
		a.record.State.RevokedAt = observedAt
	}
	if r.Generation > a.record.State.Generation {
		a.record.State.Generation = r.Generation
	}
	if a.supervisor == nil {
		st := prior
		if st.Phase != Gone || !st.Revoked || st.RevokedAt.IsZero() || st.TerminatedAt.IsZero() || st.CleanedAt.IsZero() || st.Error != "" || st.ObservationFailed {
			a.record.State.Phase = Revoked
		}
	} else {
		// Open publishes under b.mu. The pre-lock lookup can miss that publication;
		// deliver the terminal latch again before acknowledging durable revocation.
		a.supervisor.Revoke(a.record.State.Generation)
	}
	return b.persist(a)
}
func (b *Broker) Destroy(ctx context.Context, h Handle) error {
	observedAt := b.clock.Now().Wall
	if v, ok := b.live.Load(h); ok {
		v.(*attempt).supervisor.Revoke(0)
	}
	b.mu.Lock()
	a := b.attempts[h]
	if a == nil {
		b.mu.Unlock()
		return fmt.Errorf("unknown handle")
	}
	b.mu.Unlock()
	a.destroyMu.Lock()
	defer a.destroyMu.Unlock()
	b.mu.Lock()
	if a.record.State.Phase == Gone {
		b.mu.Unlock()
		return nil
	}
	a.record.State.Revoked = true
	if a.record.State.RevokedAt.IsZero() {
		a.record.State.RevokedAt = observedAt
	}
	s := a.supervisor
	if s != nil {
		s.Revoke(a.record.State.Generation)
	}
	persistErr := b.persist(a)
	ownership := a.record.Ownership
	b.mu.Unlock()
	var err error
	if s != nil {
		err = s.Await(ctx)
	} else {
		err = b.cfg.Provider.Reap(ctx, ownership)
	}
	b.mu.Lock()
	if err != nil {
		a.record.State.Phase = Failed
		a.record.State.Error = err.Error()
		b.fault = errors.Join(b.fault, err)
		saveErr := b.persist(a)
		b.mu.Unlock()
		return errors.Join(err, persistErr, saveErr)
	}
	a.record.State.Phase = Terminated
	a.record.State.TerminatedAt = b.clock.Now().Wall
	saveErr := b.persist(a)
	b.mu.Unlock()
	err = b.cfg.Provider.Cleanup(ctx, ownership)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		a.record.State.Phase = CleanupPending
		a.record.State.Error = err.Error()
		b.fault = errors.Join(b.fault, err)
	} else {
		a.record.State.Phase = Gone
		// Destruction proof supersedes an earlier stop/cleanup diagnostic. Keep the
		// installation fault latch closed; only the resolved record becomes clean.
		a.record.State.Error = ""
		a.record.State.CleanedAt = b.clock.Now().Wall
		b.releaseSlot(a)
	}
	return errors.Join(err, persistErr, saveErr, b.persist(a))
}
func (b *Broker) Close() error {
	// Close liveness pipes before taking the persistence lock.
	var closeErr error
	b.live.Range(func(_, v any) bool { a := v.(*attempt); a.supervisor.Revoke(0); return true })
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	var handles []Handle
	for h := range b.attempts {
		handles = append(handles, h)
	}
	b.mu.Unlock()
	for _, h := range handles {
		ctx, cancel := context.WithTimeout(context.Background(), StopAllowance)
		closeErr = errors.Join(closeErr, b.Destroy(ctx, h))
		cancel()
	}
	b.live.Range(func(_, v any) bool { closeErr = errors.Join(closeErr, v.(*attempt).parent.Close()); return true })
	return errors.Join(closeErr, b.journal.close())
}

// BeginDispatch persists intent before any guest command can be sent. false
// means the same dispatch may already have executed: callers must query its
// outcome, never resend. A different dispatch cannot share an invocation VM.
func (b *Broker) BeginDispatch(ctx context.Context, h Handle, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if id == "" || len(id) > 128 {
		return false, fmt.Errorf("invalid dispatch ID")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.attempts[h]
	if a == nil || a.supervisor == nil {
		return false, fmt.Errorf("unknown execution")
	}
	if err := b.admit(); err != nil {
		return false, err
	}
	s := a.supervisor.Snapshot()
	if a.record.State.Revoked || s.Revoked || s.Phase != Ready {
		return false, fmt.Errorf("execution not ready")
	}
	if len(a.record.DispatchIDs) > 0 {
		if a.record.DispatchIDs[0] != id {
			return false, fmt.Errorf("attempt already bound to another dispatch")
		}
		return false, nil
	}
	a.record.DispatchIDs = []string{id}
	if err := b.persist(a); err != nil {
		a.supervisor.Revoke(0)
		return false, err
	}
	return true, nil
}

// ReserveOutput must precede each host-side output allocation/write in Task 5.
func (b *Broker) ReserveOutput(ctx context.Context, h Handle, n int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	v, ok := b.live.Load(h)
	if !ok {
		return fmt.Errorf("unknown execution")
	}
	return v.(*attempt).supervisor.ReserveOutput(n)
}

// ReserveFile must precede every transfer, including files copied into the VM.
func (b *Broker) ReserveFile(ctx context.Context, h Handle, n int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	v, ok := b.live.Load(h)
	if !ok {
		return fmt.Errorf("unknown execution")
	}
	return v.(*attempt).supervisor.ReserveFile(n)
}

// supervisorRetired is read under b.mu. A positive physical-termination proof
// survives provider RPC retirement; storage cleanup is still independently
// required before Destroy releases the slot. An incomplete or failed observation
// is never such proof, and this predicate never clears an installation fault.
func (a *attempt) supervisorRetired() bool {
	st := a.record.State
	if st.Error != "" || st.TerminatedAt.IsZero() {
		return false
	}
	return (st.Phase == Terminated && st.Revoked) || (st.Phase == Gone && !st.CleanedAt.IsZero())
}

// observeSupervisor merges observations under b.mu. Neither a stale RPC snapshot
// nor helper lifecycle observations may clear the broker's terminal latch.
func (a *attempt) observeSupervisor(now time.Time) {
	if a.supervisorRetired() {
		return
	}
	prior := a.record.State
	observed := a.supervisor.Snapshot()
	// Only an actual supervisor snapshot can supply a missing observation time.
	// A synthetic failure closes admission but is not physical revoke evidence.
	if !observed.ObservationFailed && observed.Revoked && observed.RevokedAt.IsZero() {
		observed.RevokedAt = now
	}
	if prior.Revoked && !observed.Revoked {
		observed.Revoked = true
		if observed.Phase == Ready || observed.Phase == Starting || observed.Phase == Reserved {
			observed.Phase = Revoked
		}
	}
	observed.Generation = max(prior.Generation, observed.Generation)
	if !prior.RevokedAt.IsZero() {
		observed.RevokedAt = prior.RevokedAt
	}
	if !prior.TerminatedAt.IsZero() {
		observed.TerminatedAt = prior.TerminatedAt
	}
	if !prior.CleanedAt.IsZero() {
		observed.CleanedAt = prior.CleanedAt
	}
	a.record.State = observed
}

// releaseSlot atomically claims release ownership under b.mu. A prior snapshot
// cannot authorize a drain: admission-error and Destroy cleanup may overlap.
func (b *Broker) releaseSlot(a *attempt) {
	if !a.slot {
		return
	}
	a.slot = false
	<-b.slots
}
