package desktopvm

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

type blockedOpenProvider struct {
	Provider
	entered, release chan struct{}
}

func (p *blockedOpenProvider) Open(ctx context.Context, spec WorkerSpec) (SupervisorClient, error) {
	close(p.entered)
	<-p.release
	return p.Provider.Open(ctx, spec)
}

// Observe the blocked call, rather than sleeping and assuming it passed its
// initial live lookup. Open holds b.mu until the test explicitly releases it.
func waitBrokerMutex(t *testing.T, method string) {
	t.Helper()
	require.Eventually(t, func() bool {
		stack := make([]byte, 1<<20)
		n := runtime.Stack(stack, true)
		for _, g := range strings.Split(string(stack[:n]), "\n\n") {
			if strings.Contains(g, "(*Broker)."+method+"(") && strings.Contains(g, "Mutex.Lock") {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond, "%s did not block on broker publication", method)
}
func signedGrant(t *testing.T, b *Broker, request executionlease.RenewalRequest, key ed25519.PrivateKey) executionlease.Grant {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	require.NoError(t, err)
	now := b.clock.Now().Wall
	data, err := json.Marshal(executionlease.Claims{RenewalRequest: request, Generation: 1, Sequence: 1, IssuedAt: now, ExpiresAt: now.Add(10 * time.Second)})
	require.NoError(t, err)
	signed, err := signer.Sign(data)
	require.NoError(t, err)
	token, err := signed.CompactSerialize()
	require.NoError(t, err)
	return executionlease.Grant{Signed: token}
}
func TestTerminalOperationDuringSupervisorPublication(t *testing.T) {
	for _, operation := range []string{"Revoke", "Destroy"} {
		t.Run(operation, func(t *testing.T) {
			b, p, _, r, key, _ := setup(t)
			h, err := b.Recover(context.Background(), r.Scope)
			require.NoError(t, err)
			blocked := &blockedOpenProvider{Provider: p, entered: make(chan struct{}), release: make(chan struct{})}
			b.cfg.Provider = blocked
			release := sync.OnceFunc(func() { close(blocked.release) })
			defer release()
			challenge := make(chan executionlease.RenewalRequest, 1)
			challengeErr := make(chan error, 1)
			go func() {
				req, err := b.ExecutionChallenge(context.Background(), h, r.Scope, r.AbsoluteExpiry)
				challenge <- req
				challengeErr <- err
			}()
			<-blocked.entered
			done := make(chan error, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			go func() {
				if operation == "Revoke" {
					done <- b.Revoke(ctx, h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 7})
				} else {
					done <- b.Destroy(ctx, h)
				}
			}()
			waitBrokerMutex(t, operation)
			release()
			req := <-challenge
			require.NoError(t, <-challengeErr)
			require.NoError(t, <-done)
			state, err := b.Status(context.Background(), h)
			require.NoError(t, err)
			require.True(t, state.Revoked, "snapshot must not clear the acknowledged terminal latch")
			require.Error(t, b.AcceptExecutionGrant(context.Background(), h, signedGrant(t, b, req, key)))
			_, err = b.Ensure(context.Background(), r)
			require.Error(t, err)
			require.False(t, p.w.alive())
		})
	}
}

type blockedCleanupProvider struct {
	Provider
	target           Handle
	entered, release chan struct{}
	once             sync.Once
}

func (p *blockedCleanupProvider) Cleanup(ctx context.Context, o Ownership) error {
	if o.Handle == p.target {
		p.once.Do(func() { close(p.entered); <-p.release })
	}
	return p.Provider.Cleanup(ctx, o)
}

// Pause Destroy after its earlier slot observation. Invoke precisely the same
// error-cleanup operation used by Ensure, before allowing Destroy to complete.
// This controls the otherwise tiny unlock/relock window without a scheduler race
// or a test hook in production. The second case models another owned permit.
func TestAdmissionErrorReleaseRacesDestroy(t *testing.T) {
	for _, capacity := range []int{1, 2} {
		t.Run(fmt.Sprint(capacity), func(t *testing.T) {
			b, p, _, r, key, _ := setup(t)
			b.slots = make(chan struct{}, capacity)
			h := authorize(t, b, r, key, 1)
			_, err := b.Ensure(context.Background(), r)
			require.NoError(t, err)
			if capacity == 2 {
				b.slots <- struct{}{}
			}
			blocked := &blockedCleanupProvider{Provider: p, target: h, entered: make(chan struct{}), release: make(chan struct{})}
			b.cfg.Provider = blocked
			done := make(chan error, 1)
			go func() { done <- b.Destroy(context.Background(), h) }()
			<-blocked.entered
			b.mu.Lock()
			b.releaseSlot(b.attempts[h])
			b.mu.Unlock()
			require.Equal(t, capacity-1, len(b.slots))
			close(blocked.release)
			completed := false
			select {
			case err := <-done:
				require.NoError(t, err)
				completed = true
			case <-time.After(time.Second):
				// Rescue the pre-fix double drain so failure does not strand test cleanup.
				b.slots <- struct{}{}
				require.NoError(t, <-done)
			}
			require.True(t, completed, "Destroy drained an already-released permit and blocked")
			require.Equal(t, capacity-1, len(b.slots), "Destroy consumed another attempt's permit")
			if capacity == 2 {
				<-b.slots
			}
		})
	}
}

func TestEnsureJournalErrorDuringDestroy(t *testing.T) {
	b, p, _, r, key, cfg := setup(t)
	h := authorize(t, b, r, key, 1)
	blocked := &blockedCleanupProvider{Provider: p, target: h, entered: make(chan struct{}), release: make(chan struct{})}
	b.cfg.Provider = blocked
	release := sync.OnceFunc(func() { close(blocked.release) })
	defer release()
	b.journal.mu.Lock()
	ensureDone := make(chan error, 1)
	go func() { _, err := b.Ensure(context.Background(), r); ensureDone <- err }()
	waitBrokerMutex(t, "Ensure")
	require.NoError(t, os.Rename(cfg.Directory, cfg.Directory+"-saved"))
	require.NoError(t, os.WriteFile(cfg.Directory, []byte("write failure"), 0600))
	defer func() {
		require.NoError(t, os.Remove(cfg.Directory))
		require.NoError(t, os.Rename(cfg.Directory+"-saved", cfg.Directory))
	}()
	destroyDone := make(chan error, 1)
	go func() { destroyDone <- b.Destroy(context.Background(), h) }()
	waitBrokerMutex(t, "Destroy")
	b.journal.mu.Unlock()
	require.Error(t, <-ensureDone)
	select {
	case <-blocked.entered:
	case <-time.After(time.Second):
		t.Fatal("Destroy never reached cleanup")
	}
	release()
	require.Error(t, <-destroyDone, "journal error must still be surfaced")
	require.Empty(t, b.slots, "failed Ensure and Destroy must release only their shared permit")
	b.mu.Lock()
	slot := b.attempts[h].slot
	phase := b.attempts[h].record.State.Phase
	b.mu.Unlock()
	require.False(t, slot)
	require.Equal(t, Gone, phase)
}

type staleSnapshotProvider struct{ *fakeProvider }

func (p staleSnapshotProvider) Open(ctx context.Context, spec WorkerSpec) (SupervisorClient, error) {
	s, err := p.fakeProvider.Open(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &staleSnapshotClient{SupervisorClient: s}, nil
}

type staleSnapshotClient struct {
	SupervisorClient
	mu     sync.Mutex
	cached State
}

func (s *staleSnapshotClient) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.SupervisorClient.Snapshot()
	if !current.Revoked {
		s.cached = current
	}
	return s.cached
}
func TestStaleSupervisorSnapshotCannotClearTerminalEvidence(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	b.cfg.Provider = staleSnapshotProvider{p}
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(context.Background(), r)
	require.NoError(t, err)
	require.NoError(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 7}))
	state, err := b.Status(context.Background(), h)
	require.NoError(t, err)
	require.True(t, state.Revoked)
	require.Equal(t, uint64(7), state.Generation)
	require.Equal(t, Revoked, state.Phase)
	_, err = b.BeginDispatch(context.Background(), h, "stale-dispatch")
	require.Error(t, err)
	_, err = b.Ensure(context.Background(), r)
	require.Error(t, err)
}
