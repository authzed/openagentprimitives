package desktopvm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu    sync.Mutex
	n     time.Duration
	ticks chan time.Time
}

func (c *fakeClock) Now() executionlease.ClockReading {
	c.mu.Lock()
	defer c.mu.Unlock()
	return executionlease.ClockReading{Wall: time.Unix(1700000000, 0).Add(c.n), Monotonic: c.n}
}
func (c *fakeClock) Tick() <-chan time.Time { return c.ticks }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.n += d
	c.mu.Unlock()
	c.ticks <- time.Now()
}

type fakeWorker struct {
	starts                             int
	configureStarted, configureRelease chan struct{}
	waitRelease                        chan struct{}
	resources                          Resources
	mu                                 sync.Mutex
	live                               bool
	killed                             chan struct{}
	start                              chan struct{}
	release                            chan struct{}
	killErr                            error
	once                               sync.Once
}

func (w *fakeWorker) Start(ctx context.Context) error {
	w.mu.Lock()
	w.starts++
	w.mu.Unlock()
	if w.start != nil {
		close(w.start)
		<-w.release
	}
	w.mu.Lock()
	w.live = true
	w.mu.Unlock()
	return nil
}
func (w *fakeWorker) Stop(context.Context) error { return w.Kill() }
func (w *fakeWorker) Kill() error {
	if w.killErr != nil {
		return w.killErr
	}
	w.mu.Lock()
	w.live = false
	w.mu.Unlock()
	w.once.Do(func() { close(w.killed) })
	return nil
}
func (w *fakeWorker) Wait() error {
	<-w.killed
	if w.waitRelease != nil {
		<-w.waitRelease
	}
	return nil
}
func (w *fakeWorker) alive() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.live }

type fakeProvider struct {
	w          *fakeWorker
	cleanupErr error
	recovered  []Ownership
	clock      *fakeClock
}

func (p *fakeProvider) Open(ctx context.Context, spec WorkerSpec) (SupervisorClient, error) {
	return NewSupervisor(spec, p.w, p.clock)
}
func (p *fakeProvider) Reap(ctx context.Context, o Ownership) error {
	p.recovered = append(p.recovered, o)
	return p.w.Kill()
}
func (p *fakeProvider) Cleanup(context.Context, Ownership) error { return p.cleanupErr }
func setup(t *testing.T) (*Broker, *fakeProvider, *fakeClock, ProvisionRequest, ed25519.PrivateKey, Config) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	c := &fakeClock{ticks: make(chan time.Time, 100)}
	p := &fakeProvider{w: &fakeWorker{killed: make(chan struct{})}, clock: c}
	cfg := Config{Directory: filepath.Join(t.TempDir(), "journal"), InstallationID: "install", PublicKey: pub, Limits: Limits{MaxQueued: 2, MaxRecords: 20, CPUs: 2, MemoryBytes: 1 << 30, DiskBytes: 1 << 30, OutputBytes: 1024, FileBytes: 1024, Files: 2, MaxDuration: time.Minute}, Provider: p, Clock: c}
	b, err := NewBroker(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { p.cleanupErr = nil; require.NoError(t, b.Close()) })
	r := ProvisionRequest{Scope: executionlease.Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "digest"}, AbsoluteExpiry: c.Now().Wall.Add(time.Minute), Resources: Resources{CPUs: 1, MemoryBytes: 1024, DiskBytes: 1024}}
	return b, p, c, r, priv, cfg
}
func authorize(t *testing.T, b *Broker, r ProvisionRequest, key ed25519.PrivateKey, seq uint64) Handle {
	t.Helper()
	h, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	req, err := b.ExecutionChallenge(context.Background(), h, r.Scope, r.AbsoluteExpiry)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	require.NoError(t, err)
	now := b.clock.Now().Wall
	data, err := json.Marshal(executionlease.Claims{RenewalRequest: req, Generation: 1, Sequence: seq, IssuedAt: now, ExpiresAt: now.Add(10 * time.Second)})
	require.NoError(t, err)
	signed, err := signer.Sign(data)
	require.NoError(t, err)
	token, err := signed.CompactSerialize()
	require.NoError(t, err)
	require.NoError(t, b.AcceptExecutionGrant(context.Background(), h, executionlease.Grant{Signed: token}))
	return h
}
func TestBrokerEnsureRecovery(t *testing.T) {
	b, p, _, r, key, cfg := setup(t)
	ctx := context.Background()
	h := authorize(t, b, r, key, 1)
	got, err := b.Ensure(ctx, r)
	require.NoError(t, err)
	require.Equal(t, h, got)
	got, err = b.Ensure(ctx, r)
	require.NoError(t, err)
	require.Equal(t, h, got)
	changed := r.Scope
	changed.PolicyDigest = "different"
	_, err = b.Recover(ctx, changed)
	require.Error(t, err)
	require.NoError(t, b.Revoke(ctx, h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 2}))
	require.Eventually(t, func() bool { return !p.w.alive() }, time.Second, time.Millisecond)
	require.NoError(t, b.Close())
	next, err := NewBroker(cfg)
	require.NoError(t, err)
	defer next.Close()
	got, err = next.Recover(ctx, r.Scope)
	require.NoError(t, err)
	require.Equal(t, h, got)
	_, err = next.Ensure(ctx, r)
	require.Error(t, err)
}
func TestBrokerRevokeDuringStart(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	p.w.start = make(chan struct{})
	p.w.release = make(chan struct{})
	h := authorize(t, b, r, key, 1)
	done := make(chan error, 1)
	go func() { _, err := b.Ensure(context.Background(), r); done <- err }()
	<-p.w.start
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 1}))
	close(p.w.release)
	require.Error(t, <-done)
	require.Eventually(t, func() bool { return !p.w.alive() }, time.Second, time.Millisecond)
}
func TestBrokerCleanupFailureClosesAdmission(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	p.cleanupErr = errors.New("disk busy")
	require.Error(t, b.Destroy(context.Background(), h))
	r.Scope.AttemptID = "next"
	_, err = b.Recover(context.Background(), r.Scope)
	require.Error(t, err)
	s, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.False(t, s.TerminatedAt.IsZero())
	require.Zero(t, s.CleanedAt)
}
func TestLeaseLapseNeverRevives(t *testing.T) {
	b, p, c, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	c.advance(10 * time.Second)
	require.Eventually(t, func() bool { return !p.w.alive() }, time.Second, time.Millisecond)
	_, err = b.ExecutionChallenge(context.Background(), h, r.Scope, r.AbsoluteExpiry)
	require.Error(t, err)
}
func TestMissingLeaseAndLimitsDeny(t *testing.T) {
	b, _, _, r, _, cfg := setup(t)
	_, err := b.Ensure(context.Background(), r)
	require.Error(t, err)
	cfg.Directory = filepath.Join(t.TempDir(), "journal")
	cfg.Limits.OutputBytes = 0
	_, err = NewBroker(cfg)
	require.Error(t, err)
}

func TestRecoveryReservationFencesLateEnsure(t *testing.T) {
	b, _, _, r, _, _ := setup(t)
	h, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	require.NoError(t, b.Destroy(context.Background(), h))
	_, err = b.ExecutionChallenge(context.Background(), h, r.Scope, r.AbsoluteExpiry)
	require.Error(t, err)
	_, err = b.Ensure(context.Background(), r)
	require.Error(t, err)
}
func TestJournalFailureCannotPreventKill(t *testing.T) {
	b, p, _, r, key, cfg := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	require.NoError(t, os.Rename(cfg.Directory, cfg.Directory+"-saved"))
	require.NoError(t, os.WriteFile(cfg.Directory, []byte("full"), 0600))
	require.Error(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 9}))
	require.Eventually(t, func() bool { return !p.w.alive() }, time.Second, time.Millisecond)
	require.NoError(t, os.Remove(cfg.Directory))
	require.NoError(t, os.Rename(cfg.Directory+"-saved", cfg.Directory))
	r.Scope.AttemptID = "next"
	_, err = b.Recover(context.Background(), r.Scope)
	require.Error(t, err)
}
func TestQueueConsumesLeaseDeadline(t *testing.T) {
	b, _, c, r, key, _ := setup(t)
	authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	r.Scope.AttemptID = "queued"
	authorize(t, b, r, key, 1)
	done := make(chan error, 1)
	go func() { _, e := b.Ensure(context.Background(), r); done <- e }()
	c.advance(10 * time.Second)
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("expired queue entry kept waiting")
	}
}
func TestSupervisorPhysicalStopTimeout(t *testing.T) {
	b, p, c, r, key, _ := setup(t)
	p.w.start = make(chan struct{})
	p.w.release = make(chan struct{})
	h := authorize(t, b, r, key, 1)
	done := make(chan error, 1)
	go func() { _, err := b.Ensure(context.Background(), r); done <- err }()
	<-p.w.start
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 1}))
	time.Sleep(20 * time.Millisecond)
	c.advance(5 * time.Second)
	require.Eventually(t, func() bool { s, _ := b.Status(context.Background(), h); return s.Phase == Failed }, time.Second, time.Millisecond)
	s, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.Zero(t, s.TerminatedAt)
	close(p.w.release)
	require.Error(t, <-done)
	require.Eventually(t, func() bool { return !p.w.alive() }, time.Second, time.Millisecond)
	// Uncertain status stays failed despite a late result; independent recovery is required.
	require.Error(t, b.Close())
}

func TestWorkerReceivesFrozenResourceCeilings(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	p.w.mu.Lock()
	got := p.w.resources
	p.w.mu.Unlock()
	require.Equal(t, r.Resources, got)
	changed := r
	changed.Resources.CPUs = 2
	_, err = b.Ensure(context.Background(), changed)
	require.Error(t, err)
}

func (w *fakeWorker) Configure(r Resources) error {
	if w.configureStarted != nil {
		close(w.configureStarted)
		<-w.configureRelease
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.resources = r
	return nil
}

func TestDispatchIntentIsDurableAndNeverRepeated(t *testing.T) {
	b, _, _, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	first, err := b.BeginDispatch(context.Background(), h, "dispatch-1")
	require.NoError(t, err)
	require.True(t, first)
	first, err = b.BeginDispatch(context.Background(), h, "dispatch-1")
	require.NoError(t, err)
	require.False(t, first)
	_, err = b.BeginDispatch(context.Background(), h, "dispatch-2")
	require.Error(t, err)
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 1}))
	_, err = b.BeginDispatch(context.Background(), h, "dispatch-1")
	require.Error(t, err)
}

func TestRevocationBypassesBlockedJournal(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	b.mu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 2})
	}()
	// The disk/state critical section is deliberately unavailable. Physical kill
	// must still complete; durable acknowledgment must wait for it to be released.
	stopped := false
	select {
	case <-p.w.killed:
		stopped = true
	case <-time.After(time.Second):
	}
	b.mu.Unlock()
	require.True(t, stopped)
	require.NoError(t, <-done)
}
func TestRenewalContinuesDuringBlockedStartAndAbsoluteExpiryWins(t *testing.T) {
	b, p, c, r, key, _ := setup(t)
	r.AbsoluteExpiry = c.Now().Wall.Add(15 * time.Second)
	p.w.start = make(chan struct{})
	p.w.release = make(chan struct{})
	h := authorize(t, b, r, key, 1)
	done := make(chan error, 1)
	go func() { _, err := b.Ensure(context.Background(), r); done <- err }()
	<-p.w.start
	c.advance(9 * time.Second)
	authorize(t, b, r, key, 2)
	c.advance(2 * time.Second)
	s, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.False(t, s.Revoked)
	close(p.w.release)
	require.NoError(t, <-done)
	c.advance(4 * time.Second)
	require.Eventually(t, func() bool { return !p.w.alive() }, time.Second, time.Millisecond)
	_, err = b.ExecutionChallenge(context.Background(), h, r.Scope, r.AbsoluteExpiry)
	require.Error(t, err)
}
func TestQueueCancellationDoesNotBootAndCapacityReleasesAfterCleanup(t *testing.T) {
	b, _, _, r, key, _ := setup(t)
	first := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	next := r
	next.Scope.AttemptID = "second"
	authorize(t, b, next, key, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := b.Ensure(ctx, next); done <- err }()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.attempts[attemptHandle(next.Scope)].queued }, time.Second, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("second guest bypassed one-guest ceiling: %v", err)
	default:
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, b.Destroy(context.Background(), first))
	_, err = b.Ensure(context.Background(), next)
	require.NoError(t, err)
}

func TestOutputAndFileBudgetsStopAttempt(t *testing.T) {
	for _, kind := range []string{"output", "file-bytes", "file-count"} {
		t.Run(kind, func(t *testing.T) {
			b, p, _, r, key, _ := setup(t)
			h := authorize(t, b, r, key, 1)
			_, err := b.Ensure(context.Background(), r)
			require.NoError(t, err)
			switch kind {
			case "output":
				require.NoError(t, b.ReserveOutput(context.Background(), h, 1024))
				err = b.ReserveOutput(context.Background(), h, 1)
			case "file-bytes":
				require.NoError(t, b.ReserveFile(context.Background(), h, 1024))
				err = b.ReserveFile(context.Background(), h, 1)
			case "file-count":
				require.NoError(t, b.ReserveFile(context.Background(), h, 1))
				require.NoError(t, b.ReserveFile(context.Background(), h, 1))
				err = b.ReserveFile(context.Background(), h, 1)
			}
			require.Error(t, err)
			require.Eventually(t, func() bool { return !p.w.alive() }, time.Second, time.Millisecond)
		})
	}
}
func TestKillSuccessDoesNotConfirmPhysicalWait(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	p.w.waitRelease = make(chan struct{})
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 1}))
	<-p.w.killed
	state, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.Zero(t, state.TerminatedAt)
	require.Equal(t, Stopping, state.Phase)
	close(p.w.waitRelease)
	require.Eventually(t, func() bool {
		state, err := b.Status(context.Background(), h)
		return err == nil && !state.TerminatedAt.IsZero()
	}, time.Second, time.Millisecond)
}

func TestRevokeDuringConfigurationNeverStartsVM(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	p.w.configureStarted = make(chan struct{})
	p.w.configureRelease = make(chan struct{})
	h := authorize(t, b, r, key, 1)
	done := make(chan error, 1)
	go func() { _, err := b.Ensure(context.Background(), r); done <- err }()
	<-p.w.configureStarted
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 1}))
	close(p.w.configureRelease)
	require.Error(t, <-done)
	p.w.mu.Lock()
	starts := p.w.starts
	p.w.mu.Unlock()
	require.Zero(t, starts)
}

func TestRecordQuotaFailsClosed(t *testing.T) {
	b, _, _, r, _, _ := setup(t)
	b.cfg.Limits.MaxRecords = 1
	_, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	r.Scope.AttemptID = "excess"
	_, err = b.Recover(context.Background(), r.Scope)
	require.Error(t, err)
}

func TestHostRevocationObservationSurvivesStatusAndRestart(t *testing.T) {
	b, _, clock, r, key, cfg := setup(t)
	h := authorize(t, b, r, key, 1)
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 1}))
	first, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, clock.Now().Wall, first.RevokedAt)
	clock.advance(time.Second)
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 2}))
	later, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.WithinDuration(t, first.RevokedAt, later.RevokedAt, 0)
	require.NoError(t, b.Close())
	reopened, err := NewBroker(cfg)
	require.NoError(t, err)
	defer reopened.Close()
	restored, err := reopened.Status(context.Background(), h)
	require.NoError(t, err)
	// The restored record was decoded from the journal, so compare instants:
	// the decoded location depends on the host's time zone.
	require.WithinDuration(t, first.RevokedAt, restored.RevokedAt, 0)
}

type failedObservationSupervisor struct {
	SupervisorClient
	failed bool
}

func (s *failedObservationSupervisor) Snapshot() State {
	if s.failed {
		return State{Phase: Failed, Revoked: true, Error: "supervisor RPC unavailable", ObservationFailed: true}
	}
	return State{Phase: Ready}
}
func TestFailedSupervisorObservationDoesNotFabricateRevokedAt(t *testing.T) {
	b, _, clock, r, key, _ := setup(t)
	h := authorize(t, b, r, key, 1)
	a := b.attempts[h]
	s := &failedObservationSupervisor{SupervisorClient: a.supervisor, failed: true}
	a.supervisor = s
	st, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.True(t, st.Revoked)
	require.Equal(t, Failed, st.Phase)
	require.True(t, st.RevokedAt.IsZero(), "failed RPC is not an observed revocation")
	other := r.Scope
	other.ToolCallUID = "other"
	_, err = b.Recover(context.Background(), other)
	require.Error(t, err, "failed observation must close admission")
	s.failed = false
	st, err = b.Status(context.Background(), h)
	require.NoError(t, err)
	require.True(t, st.Revoked)
	require.True(t, st.RevokedAt.IsZero(), "subsequent Ready snapshot cannot manufacture evidence from the failed observation latch")
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 2}))
	st, err = b.Status(context.Background(), h)
	require.NoError(t, err)
	require.Equal(t, clock.Now().Wall, st.RevokedAt, "explicit host revoke records actual latch observation")
}

func TestBrokerSuccessfulCleanupClearsPriorUncertainty(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	ctx := context.Background()
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(ctx, r)
	require.NoError(t, err)
	p.cleanupErr = fmt.Errorf("owned storage temporarily unavailable")
	require.Error(t, b.Destroy(ctx, h))
	state, err := b.Status(ctx, h)
	require.NoError(t, err)
	require.Equal(t, CleanupPending, state.Phase)
	require.NotEmpty(t, state.Error)
	p.cleanupErr = nil
	require.NoError(t, b.Destroy(ctx, h))
	state, err = b.Status(ctx, h)
	require.NoError(t, err)
	require.Equal(t, Gone, state.Phase)
	require.Empty(t, state.Error, "historical cleanup error must not invalidate newly confirmed destruction")
	require.False(t, state.TerminatedAt.IsZero())
	require.False(t, state.CleanedAt.IsZero())
	// Clearing resolved record uncertainty never resets the installation latch.
	_, err = b.Recover(ctx, executionlease.Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "new-call", AttemptID: "new-attempt", PolicyDigest: "digest"})
	require.Error(t, err)
}

func TestBrokerRecoveryClearsResolvedCleanupUncertainty(t *testing.T) {
	b, p, _, r, key, cfg := setup(t)
	ctx := context.Background()
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(ctx, r)
	require.NoError(t, err)
	p.cleanupErr = fmt.Errorf("synthetic cleanup interruption")
	require.Error(t, b.Destroy(ctx, h))
	require.Error(t, b.Close())
	p.cleanupErr = nil
	restarted, err := NewBroker(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restarted.Close()) })
	state, err := restarted.Status(ctx, h)
	require.NoError(t, err)
	require.Equal(t, Gone, state.Phase)
	require.False(t, state.TerminatedAt.IsZero())
	require.False(t, state.CleanedAt.IsZero())
	require.Empty(t, state.Error, "positive restart cleanup must clear historical uncertainty")
}

func TestReconstructedPositiveGoneRevokePreservesEvidence(t *testing.T) {
	b, p, c, r, _, cfg := setup(t)
	h, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	require.NoError(t, b.Destroy(context.Background(), h))
	before, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.NoError(t, b.Close())
	reopened, err := NewBroker(cfg)
	require.NoError(t, err)
	defer reopened.Close()
	reaps := len(p.recovered)
	c.advance(time.Second)
	for range 2 {
		require.NoError(t, reopened.Revoke(context.Background(), h, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 9}))
		after, err := reopened.Status(context.Background(), h)
		require.NoError(t, err)
		require.Equal(t, Gone, after.Phase)
		require.NoError(t, reopened.Destroy(context.Background(), h))
		after, err = reopened.Status(context.Background(), h)
		require.NoError(t, err)
		// after was decoded from the journal by the reopened broker; compare
		// instants, since the decoded location depends on the host's time zone.
		require.WithinDuration(t, before.RevokedAt, after.RevokedAt, 0)
		require.WithinDuration(t, before.TerminatedAt, after.TerminatedAt, 0)
		require.WithinDuration(t, before.CleanedAt, after.CleanedAt, 0)
		require.Equal(t, reaps, len(p.recovered))
	}
}

func TestIncompleteGoneDoesNotGainPositiveRevokeEvidence(t *testing.T) {
	for _, which := range []string{"not-revoked", "no-revoke-time", "no-termination", "no-cleanup", "error", "observation-failed"} {
		t.Run(which, func(t *testing.T) {
			b, _, c, r, _, _ := setup(t)
			h, err := b.Recover(context.Background(), r.Scope)
			require.NoError(t, err)
			st := State{Phase: Gone, Revoked: true, RevokedAt: c.Now().Wall, TerminatedAt: c.Now().Wall, CleanedAt: c.Now().Wall}
			switch which {
			case "not-revoked":
				st.Revoked = false
			case "no-revoke-time":
				st.RevokedAt = time.Time{}
			case "no-termination":
				st.TerminatedAt = time.Time{}
			case "no-cleanup":
				st.CleanedAt = time.Time{}
			case "error":
				st.Error = "uncertain"
			case "observation-failed":
				st.ObservationFailed = true
			}
			b.attempts[h].record.State = st
			require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID}))
			after, err := b.Status(context.Background(), h)
			require.NoError(t, err)
			require.NotEqual(t, Gone, after.Phase)
		})
	}
}
