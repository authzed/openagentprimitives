package desktopvm

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/stretchr/testify/require"
)

type pausedCleanupProvider struct {
	*cleanupClosedProvider
	entered, release chan struct{}
	once             sync.Once
	outcome          error
}

func (p *pausedCleanupProvider) Cleanup(ctx context.Context, o Ownership) error {
	if err := p.cleanupClosedProvider.Cleanup(ctx, o); err != nil {
		return err
	}
	p.once.Do(func() { close(p.entered) })
	select {
	case <-p.release:
		return p.outcome
	case <-ctx.Done():
		return ctx.Err()
	}
}
func TestBrokerCleanupOverlapDoesNotPoisonNextAdmission(t *testing.T) {
	for _, observer := range []string{"status", "challenge"} {
		t.Run(observer, func(t *testing.T) {
			b, p, _, r, key, _ := setup(t)
			c := &pausedCleanupProvider{cleanupClosedProvider: retiringProvider(b, p), entered: make(chan struct{}), release: make(chan struct{})}
			b.cfg.Provider = c
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var once sync.Once
			release := func() { once.Do(func() { close(c.release) }) }
			defer release()
			h := authorize(t, b, r, key, 1)
			_, err := b.Ensure(ctx, r)
			require.NoError(t, err)
			destroyed := make(chan error, 1)
			go func() { destroyed <- b.Destroy(ctx, h) }()
			select {
			case <-c.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			b.mu.Lock()
			before := b.attempts[h].record.State
			b.mu.Unlock()
			require.Equal(t, Terminated, before.Phase)
			require.False(t, before.TerminatedAt.IsZero())
			require.True(t, before.CleanedAt.IsZero())
			require.True(t, c.supervisors[h].closed.Load())
			if observer == "status" {
				st, e := b.Status(ctx, h)
				require.NoError(t, e)
				require.Equal(t, Terminated, st.Phase)
				require.Equal(t, before.TerminatedAt, st.TerminatedAt)
				require.False(t, st.ObservationFailed)
				require.Empty(t, st.Error)
			} else {
				_, e := b.ExecutionChallenge(ctx, h, r.Scope, r.AbsoluteExpiry)
				t.Logf("overlap challenge error=%v", e)
			}
			release()
			require.NoError(t, <-destroyed)
			final, err := b.Status(ctx, h)
			require.NoError(t, err)
			require.Equal(t, Gone, final.Phase)
			require.Empty(t, final.Error)
			next := r.Scope
			next.ToolCallUID = "next-call"
			next.AttemptID = "next-attempt"
			_, err = b.Recover(ctx, next)
			require.NoError(t, err, "positive cleanup must not leave a fault caused solely by polling its retired RPC")
		})
	}
}

func TestBrokerCleanupPreservesLateEnsureAndRevoke(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	c := &pausedCleanupProvider{cleanupClosedProvider: retiringProvider(b, p), entered: make(chan struct{}), release: make(chan struct{})}
	b.cfg.Provider = c
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(c.release) }) }
	defer release()
	h := authorize(t, b, r, key, 1)
	s := c.supervisors[h]
	s.startReturned = make(chan struct{})
	s.allowStartReturn = make(chan struct{})
	var startOnce sync.Once
	releaseStart := func() { startOnce.Do(func() { close(s.allowStartReturn) }) }
	defer releaseStart()
	ensured := make(chan error, 1)
	go func() { _, e := b.Ensure(ctx, r); ensured <- e }()
	select {
	case <-s.startReturned:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	destroyed := make(chan error, 1)
	go func() { destroyed <- b.Destroy(ctx, h) }()
	select {
	case <-c.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	b.mu.Lock()
	terminated := b.attempts[h].record.State.TerminatedAt
	b.mu.Unlock()
	releaseStart()
	require.NoError(t, <-ensured)
	state, err := b.Status(ctx, h)
	require.NoError(t, err)
	require.Equal(t, Terminated, state.Phase)
	require.Equal(t, terminated, state.TerminatedAt)
	require.Empty(t, state.Error)
	require.NoError(t, b.Revoke(ctx, h, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 9}))
	state, err = b.Status(ctx, h)
	require.NoError(t, err)
	require.Equal(t, Terminated, state.Phase)
	require.Equal(t, terminated, state.TerminatedAt)
	require.EqualValues(t, 9, state.Generation)
	release()
	require.NoError(t, <-destroyed)
	next := r.Scope
	next.AttemptID = "next"
	_, err = b.Recover(ctx, next)
	require.NoError(t, err)
}
func TestBrokerNextEnsureWaitsForCleanupProof(t *testing.T) {
	b, p, _, r, key, _ := setup(t)
	c := &pausedCleanupProvider{cleanupClosedProvider: retiringProvider(b, p), entered: make(chan struct{}), release: make(chan struct{})}
	b.cfg.Provider = c
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var once sync.Once
	release := func() { once.Do(func() { close(c.release) }) }
	defer release()
	h := authorize(t, b, r, key, 1)
	_, err := b.Ensure(ctx, r)
	require.NoError(t, err)
	destroyed := make(chan error, 1)
	go func() { destroyed <- b.Destroy(ctx, h) }()
	select {
	case <-c.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	next := r
	next.Scope.AttemptID = "next"
	next.Scope.ToolCallUID = "next"
	second := authorize(t, b, next, key, 1)
	seen := make(chan struct{})
	c.supervisors[second].snapshotSeen = seen
	ensured := make(chan error, 1)
	go func() { _, e := b.Ensure(ctx, next); ensured <- e }()
	select {
	case <-seen:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Snapshot occurs under broker.mu in admission. Acquiring the same lock
	// after its signal proves Ensure has reached the occupied-slot wait.
	b.mu.Lock()
	queued := b.attempts[second].queued
	held := b.attempts[h].slot
	b.mu.Unlock()
	require.True(t, queued)
	require.True(t, held)
	require.Len(t, b.slots, 1)
	c.workers[second].mu.Lock()
	starts := c.workers[second].starts
	c.workers[second].mu.Unlock()
	require.Zero(t, starts)
	release()
	require.NoError(t, <-destroyed)
	require.NoError(t, <-ensured)
	require.NoError(t, b.Destroy(ctx, second))
}
func TestBrokerCleanupOverlapFailuresRemainLatched(t *testing.T) {
	for _, kind := range []string{"cleanup", "persistence"} {
		t.Run(kind, func(t *testing.T) {
			b, p, _, r, key, cfg := setup(t)
			c := &pausedCleanupProvider{cleanupClosedProvider: retiringProvider(b, p), entered: make(chan struct{}), release: make(chan struct{})}
			b.cfg.Provider = c
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var once sync.Once
			release := func() { once.Do(func() { close(c.release) }) }
			defer release()
			h := authorize(t, b, r, key, 1)
			_, err := b.Ensure(ctx, r)
			require.NoError(t, err)
			if kind == "cleanup" {
				c.outcome = errors.New("cleanup still uncertain")
			}
			destroyed := make(chan error, 1)
			go func() { destroyed <- b.Destroy(ctx, h) }()
			select {
			case <-c.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if kind == "persistence" {
				require.NoError(t, os.Rename(cfg.Directory, cfg.Directory+"-saved"))
				require.NoError(t, os.WriteFile(cfg.Directory, []byte("blocked"), 0600))
				require.Error(t, b.Revoke(ctx, h, RevocationRequest{OwnerUID: r.Scope.OwnerUID, AttemptID: r.Scope.AttemptID, Generation: 9}))
				require.NoError(t, os.Remove(cfg.Directory))
				require.NoError(t, os.Rename(cfg.Directory+"-saved", cfg.Directory))
			}
			release()
			err = <-destroyed
			if kind == "cleanup" {
				require.ErrorContains(t, err, "cleanup still uncertain")
				require.Len(t, b.slots, 1)
				c.outcome = nil
			} else {
				require.NoError(t, err)
			}
			_, err = b.Recover(ctx, executionlease.Scope{InstallationID: r.Scope.InstallationID, OwnerUID: r.Scope.OwnerUID, ToolCallUID: "new", AttemptID: "new", PolicyDigest: r.Scope.PolicyDigest})
			require.Error(t, err)
		})
	}
}
