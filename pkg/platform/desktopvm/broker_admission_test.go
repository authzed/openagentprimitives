package desktopvm

import (
	"context"
	"net/rpc"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type cleanupClosedSupervisor struct {
	SupervisorClient
	closed                          atomic.Bool
	snapshots                       atomic.Int32
	startReturned, allowStartReturn chan struct{}
	snapshotSeen                    chan struct{}
	snapshotOnce                    sync.Once
}

func (s *cleanupClosedSupervisor) Snapshot() State {
	s.snapshots.Add(1)
	if s.snapshotSeen != nil {
		s.snapshotOnce.Do(func() { close(s.snapshotSeen) })
	}
	if s.closed.Load() {
		return State{Phase: Failed, Revoked: true, ObservationFailed: true, Error: rpc.ErrShutdown.Error()}
	}
	return s.SupervisorClient.Snapshot()
}

func (s *cleanupClosedSupervisor) Start(ctx context.Context, r Resources) error {
	err := s.SupervisorClient.Start(ctx, r)
	if s.startReturned != nil {
		close(s.startReturned)
		select {
		case <-s.allowStartReturn:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

// Like VZ, successful Cleanup retires the RPC client. Each Open gets a new
// supervisor and worker, so this also checks the next invocation is fresh.
type cleanupClosedProvider struct {
	*fakeProvider
	mu          sync.Mutex
	supervisors map[Handle]*cleanupClosedSupervisor
	workers     map[Handle]*fakeWorker
}

func (p *cleanupClosedProvider) Open(_ context.Context, spec WorkerSpec) (SupervisorClient, error) {
	w := &fakeWorker{killed: make(chan struct{})}
	s, err := NewSupervisor(spec, w, p.clock)
	if err != nil {
		return nil, err
	}
	closed := &cleanupClosedSupervisor{SupervisorClient: s}
	p.mu.Lock()
	p.supervisors[spec.Ownership.Handle] = closed
	p.workers[spec.Ownership.Handle] = w
	p.mu.Unlock()
	return closed, nil
}
func (p *cleanupClosedProvider) Cleanup(ctx context.Context, o Ownership) error {
	if err := p.fakeProvider.Cleanup(ctx, o); err != nil {
		return err
	}
	p.mu.Lock()
	s := p.supervisors[o.Handle]
	p.mu.Unlock()
	if s != nil {
		s.closed.Store(true)
	}
	return nil
}
func (p *cleanupClosedProvider) Reap(_ context.Context, o Ownership) error {
	p.mu.Lock()
	w := p.workers[o.Handle]
	p.mu.Unlock()
	if w != nil {
		return w.Kill()
	}
	return nil
}
func retiringProvider(b *Broker, p *fakeProvider) *cleanupClosedProvider {
	c := &cleanupClosedProvider{fakeProvider: p, supervisors: map[Handle]*cleanupClosedSupervisor{}, workers: map[Handle]*fakeWorker{}}
	b.cfg.Provider = c
	return c
}
func TestBrokerCleanGoneDoesNotPollRetiredSupervisor(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	c := retiringProvider(b, p)
	ctx := context.Background()
	first := authorize(t, b, r, key, 1)
	_, err := b.Ensure(ctx, r)
	require.NoError(t, err)
	require.NoError(t, b.Destroy(ctx, first))
	state, err := b.Status(ctx, first)
	require.NoError(t, err)
	require.Equal(t, Gone, state.Phase)
	require.False(t, state.TerminatedAt.IsZero())
	require.False(t, state.CleanedAt.IsZero())
	require.Empty(t, state.Error)
	require.True(t, c.supervisors[first].closed.Load())
	before := c.supervisors[first].snapshots.Load()
	next := r
	next.Scope.ToolCallUID = "second-call"
	next.Scope.AttemptID = "second-attempt"
	second, err := b.Recover(ctx, next.Scope)
	require.NoError(t, err)
	require.Equal(t, second, authorize(t, b, next, key, 1))
	got, err := b.Ensure(ctx, next)
	require.NoError(t, err)
	require.Equal(t, second, got)
	require.NotEqual(t, first, second)
	require.NotSame(t, c.supervisors[first], c.supervisors[second])
	require.NotSame(t, c.workers[first], c.workers[second])
	require.Equal(t, before, c.supervisors[first].snapshots.Load(), "retired RPC must not be queried by admission")
	require.Len(t, b.attempts, 2, "cleaned ownership tombstone remains for replay/quota accounting")
	require.Equal(t, 1, c.workers[second].starts)
	require.NoError(t, b.Destroy(ctx, second))
}
func TestBrokerRetiredSupervisorDoesNotBypassUncertaintyOrLatches(t *testing.T) {
	for _, kind := range []string{"missing-termination", "missing-cleanup", "record-error", "cleanup-pending", "live-failed", "prior-fault", "installation-stop", "terminated-unrevoked", "terminated-missing-time", "terminated-error"} {
		t.Run(kind, func(t *testing.T) {
			b, p, _, r, key, _ := setup(t)
			c := retiringProvider(b, p)
			ctx := context.Background()
			h := authorize(t, b, r, key, 1)
			_, err := b.Ensure(ctx, r)
			require.NoError(t, err)
			require.NoError(t, b.Destroy(ctx, h))
			a := b.attempts[h]
			saved := a.record.State
			switch kind {
			case "terminated-unrevoked":
				a.record.State.Phase = Terminated
				a.record.State.Revoked = false
			case "terminated-missing-time":
				a.record.State.Phase = Terminated
				a.record.State.TerminatedAt = time.Time{}
			case "terminated-error":
				a.record.State.Phase = Terminated
				a.record.State.Error = "unconfirmed termination"
			case "missing-termination":
				a.record.State.TerminatedAt = time.Time{}
			case "missing-cleanup":
				a.record.State.CleanedAt = time.Time{}
			case "record-error":
				a.record.State.Error = "unresolved cleanup"
			case "cleanup-pending":
				a.record.State.Phase = CleanupPending
			case "live-failed":
				a.record.State.Phase = Ready
			case "prior-fault":
				b.fault = rpc.ErrShutdown
			case "installation-stop":
				b.installationRevoked.Store(true)
			}
			before := c.supervisors[h].snapshots.Load()
			next := r.Scope
			next.ToolCallUID = "second-call"
			next.AttemptID = "second-attempt"
			_, err = b.Recover(ctx, next)
			require.Error(t, err)
			require.Len(t, b.attempts, 1, "failed admission must not reserve another domain")
			if kind != "prior-fault" && kind != "installation-stop" {
				require.Greater(t, c.supervisors[h].snapshots.Load(), before, "uncertain records still require observation")
			}
			a.record.State = saved // restore only synthetic test corruption for cleanup
		})
	}
}
