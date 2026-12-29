//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"net"
	"net/rpc"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOwnershipTokenMismatchCannotReap(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	o := desktopvm.Ownership{Handle: "attempt", Token: "token-one", Directory: dir}
	require.NoError(t, saveDomain(domainRecord{Version: 1, Ownership: o}))
	o.Token = "token-two"
	require.Error(t, reapDomain(context.Background(), o))
}
func TestUnknownBootCannotBecomeAbsenceProof(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	o := desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}
	require.NoError(t, saveDomain(domainRecord{Version: 1, Ownership: o, BootDispatched: true}))
	require.ErrorContains(t, reapDomain(context.Background(), o), "unacknowledged")
}
func TestOwnershipSymlinkRejected(t *testing.T) {
	dir := canonicalTemp(t)
	target := filepath.Join(canonicalTemp(t), "target")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, "domain.json")))
	_, err := loadDomain(desktopvm.Ownership{Handle: "a", Token: "t", Directory: dir})
	require.Error(t, err)
}

func canonicalTemp(t *testing.T) string {
	t.Helper()
	d, e := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, e)
	return d
}

func TestReapRejectsUnrelatedHelperIdentity(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	id, e := processIdentity(cmd.Process.Pid)
	require.NoError(t, e)
	defer func() {
		if e := signalIdentity(id, syscall.SIGKILL); e != nil {
			t.Log(e)
		}
		if e := cmd.Wait(); e != nil {
			t.Log(e)
		}
	}()
	o := desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}
	require.NoError(t, saveDomain(domainRecord{Version: 1, Ownership: o, Helper: &id}))
	executable, e := os.Executable()
	require.NoError(t, e)
	p, e := New(Config{WorkerPath: executable, Image: Image{Path: "/private/image", SHA256: strings.Repeat("a", 64)}, VsockPort: 5052})
	require.NoError(t, e)
	require.ErrorContains(t, p.Reap(context.Background(), o), "unrelated")
	got, e := processIdentity(id.PID)
	require.NoError(t, e)
	require.Equal(t, id, got)
}

func TestNativeStartIntentBindsExactHelperOnce(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	o := desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}
	id, e := processIdentity(os.Getpid())
	require.NoError(t, e)
	require.NoError(t, saveDomain(domainRecord{Version: 1, Ownership: o, Helper: &id, BootDispatched: true}))
	require.NoError(t, persistNativeStart(o))
	require.Error(t, persistNativeStart(o))
	intent, e := loadNativeStart(o)
	require.NoError(t, e)
	require.Equal(t, id, intent.Helper)
}

func TestReapRejectsCurrentPIDWithWrongSupervisorBirth(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	o := desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}
	id, e := processIdentity(os.Getpid())
	require.NoError(t, e)
	id.Version++
	require.NoError(t, saveDomain(domainRecord{Version: 1, Ownership: o, Supervisor: &id}))
	require.ErrorContains(t, reapDomain(context.Background(), o), "identity mismatch")
}

// The channel barrier reproduces a Reap snapshot preceding Start's durable
// dispatch write. There is deliberately no VM, helper, or physical identity.
func TestReapSnapshotCannotRollbackConcurrentBootDispatch(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	o := desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}
	executable, err := os.Executable()
	require.NoError(t, err)
	executable, err = filepath.EvalSymlinks(executable)
	require.NoError(t, err)
	p, err := New(Config{WorkerPath: executable, Image: Image{Path: "/private/image", SHA256: strings.Repeat("a", 64)}, VsockPort: 5052})
	require.NoError(t, err)
	// These identities are synthetic and are only passed to the fake fence below.
	supervisor := processID{PID: 100001, Version: 1, Executable: executable}
	helper := processID{PID: 100002, Version: 2, Executable: executable}
	initial := domainRecord{Version: 1, Ownership: o, Supervisor: &supervisor}
	require.NoError(t, saveDomain(initial))
	read := make(chan struct{})
	resume := make(chan struct{})
	result := make(chan error, 1)
	fenced := map[processID]bool{}
	recoveryActive := false
	ops := terminationOps{
		signal: func(id processID, sig syscall.Signal) error { fenced[id] = true; return nil },
		absent: func(id processID) (bool, error) { return fenced[id], nil },
		discover: func(context.Context, desktopvm.Ownership) ([]processID, error) {
			require.True(t, fenced[supervisor])
			require.True(t, fenced[helper])
			return nil, nil // deterministic empty physical scan
		},
		physical: func(context.Context, desktopvm.Ownership, processID) error {
			t.Error("no physical identity expected")
			return nil
		},
	}
	ensureRecovery := func(context.Context, desktopvm.Ownership) error { recoveryActive = true; return nil }
	go func() {
		result <- p.reapUsing(context.Background(), o, func(ctx context.Context, r domainRecord) error {
			close(read)
			<-resume
			return terminateDomainUsing(ctx, r, ops)
		}, ensureRecovery)
	}()
	<-read
	advanced := initial
	advanced.Helper = &helper
	advanced.BootDispatched = true
	require.NoError(t, saveDomain(advanced))
	close(resume)
	require.ErrorContains(t, <-result, "unacknowledged")
	r, err := loadDomain(o)
	require.NoError(t, err)
	require.True(t, r.BootDispatched)
	require.True(t, r.Fencing)
	require.False(t, r.Fenced) // never publishes successful termination evidence
	require.Equal(t, helper, *r.Helper)
	require.True(t, recoveryActive)
	require.ErrorContains(t, saveDomain(initial), "fenced")
	// Cleanup executes the same Reap control flow and cannot delete the ledger.
	reap := func(ctx context.Context, o desktopvm.Ownership) error {
		return p.reapUsing(ctx, o, func(ctx context.Context, r domainRecord) error { return terminateDomainUsing(ctx, r, ops) }, ensureRecovery)
	}
	require.ErrorContains(t, p.cleanupUsing(context.Background(), o, reap), "unacknowledged")
	_, err = os.Stat(filepath.Join(dir, "domain.json"))
	require.NoError(t, err)
	require.True(t, recoveryActive)
}

func TestStaleDomainSaveCannotRollbackLaunchEvidence(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	o := desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}
	old := domainRecord{Version: 1, Ownership: o}
	require.NoError(t, saveDomain(old))
	newer := old
	newer.BootDispatched = true
	require.NoError(t, saveDomain(newer))
	require.NoError(t, saveDomain(old))
	r, err := loadDomain(o)
	require.NoError(t, err)
	require.True(t, r.BootDispatched)
}

func TestTerminationFencesActorsBeforeContendedLedgerLock(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	r := domainRecord{Version: 1, Ownership: desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}, Helper: &processID{PID: 100002}}
	require.NoError(t, saveDomain(r))
	lock, err := os.OpenFile(filepath.Join(dir, "domain.lock"), os.O_CREATE|os.O_RDWR, 0600)
	require.NoError(t, err)
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX))
	killed := make(chan struct{}, 2)
	result := make(chan error, 1)
	go func() {
		result <- terminateDomainUsing(context.Background(), r, terminationOps{
			signal:   func(processID, syscall.Signal) error { killed <- struct{}{}; return nil },
			absent:   func(processID) (bool, error) { return true, nil },
			discover: func(context.Context, desktopvm.Ownership) ([]processID, error) { return nil, nil },
		})
	}()
	var early bool
	select {
	case <-killed:
		early = true
	case <-time.After(100 * time.Millisecond):
	}
	var returned bool
	select {
	case err = <-result:
		returned = true
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, lock.Close())
	if !returned {
		<-result
	}
	require.True(t, early, "physical fencing must not queue behind ledger I/O")
	require.True(t, returned, "lock contention must return uncertainty rather than block")
	require.Error(t, err)
}

func TestTerminationRetriesOwnedLedgerContentionWithinDeadline(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	r := domainRecord{Version: 1, Ownership: desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}}
	require.NoError(t, saveDomain(r))
	lock, err := os.OpenFile(filepath.Join(dir, "domain.lock"), os.O_RDWR, 0600)
	require.NoError(t, err)
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- terminateDomainWith(ctx, r, terminationOps{
			signal:   func(processID, syscall.Signal) error { return nil },
			absent:   func(processID) (bool, error) { return true, nil },
			discover: func(context.Context, desktopvm.Ownership) ([]processID, error) { return nil, nil },
		})
	}()
	select {
	case err = <-done:
		t.Fatalf("termination returned before the owned lock was released: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
	require.NoError(t, lock.Close())
	require.NoError(t, <-done)
	observed, err := loadDomain(r.Ownership)
	require.NoError(t, err)
	require.True(t, observed.Fenced)
}

func TestTerminationRetainsUncertaintyWhenOwnedLedgerStaysLocked(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	r := domainRecord{Version: 1, Ownership: desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}}
	require.NoError(t, saveDomain(r))
	lock, err := os.OpenFile(filepath.Join(dir, "domain.lock"), os.O_RDWR, 0600)
	require.NoError(t, err)
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX))
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 125*time.Millisecond)
	defer cancel()
	err = terminateDomainWith(ctx, r, terminationOps{
		signal:   func(processID, syscall.Signal) error { return nil },
		absent:   func(processID) (bool, error) { return true, nil },
		discover: func(context.Context, desktopvm.Ownership) ([]processID, error) { return nil, nil },
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	observed, err := loadDomain(r.Ownership)
	require.NoError(t, err)
	require.False(t, observed.Fenced)
}

func TestFinalFencingRejectsAdvancedRecoveryEvidence(t *testing.T) {
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	r := domainRecord{Version: 1, Ownership: desktopvm.Ownership{Handle: "attempt", Token: "token", Directory: dir}}
	require.NoError(t, saveDomain(r))
	err := terminateDomainUsing(context.Background(), r, terminationOps{
		discover: func(context.Context, desktopvm.Ownership) ([]processID, error) {
			newer := r
			newer.BootDispatched = true
			_, err := beginFencing(newer) // concurrent recovery retained newer evidence
			return nil, err
		},
	})
	require.ErrorContains(t, err, "evidence advanced")
	latest, err := loadDomain(r.Ownership)
	require.NoError(t, err)
	require.True(t, latest.BootDispatched)
	require.False(t, latest.Fenced)
}

func TestSnapshotRPCFailureIsNotRevocationObservation(t *testing.T) {
	local, peer := net.Pipe()
	require.NoError(t, peer.Close())
	p := &proxy{client: rpc.NewClient(local)}
	defer p.client.Close()
	st := p.Snapshot()
	require.Equal(t, desktopvm.Failed, st.Phase)
	require.True(t, st.Revoked, "unknown supervisor must fail admission closed")
	require.True(t, st.ObservationFailed, "RPC failure must be distinguished from supervisor evidence")
	require.True(t, st.RevokedAt.IsZero())
}
