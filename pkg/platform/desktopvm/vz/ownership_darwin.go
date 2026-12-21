//go:build darwin && arm64 && cgo

package vz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const physicalExecutable = "com.apple.Virtualization.VirtualMachine"

type domainRecord struct {
	Version                         int
	Ownership                       desktopvm.Ownership
	Supervisor, Helper, Physical    *processID
	BootDispatched, Fencing, Fenced bool
}

func validateDirectory(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return fmt.Errorf("invalid ownership directory")
	}
	canonical, e := filepath.EvalSymlinks(dir)
	if e != nil {
		return e
	}
	if canonical != dir {
		return fmt.Errorf("ownership directory must be canonical without symlink aliases")
	}
	st, e := os.Lstat(dir)
	if e != nil {
		return e
	}
	if !st.IsDir() || st.Mode().Perm() != 0700 {
		return fmt.Errorf("ownership directory must be private and real")
	}
	return nil
}

// updateDomain serializes every ledger writer across processes. The lock file is
// stable until Cleanup has fenced the actors; the replaceable JSON is not a lock.
func updateDomain(o desktopvm.Ownership, edit func(domainRecord, bool) (domainRecord, error)) error {
	if e := validateDirectory(o.Directory); e != nil {
		return e
	}
	lock, e := os.OpenFile(filepath.Join(o.Directory, "domain.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	defer closeLogged(lock)
	if e = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		return e
	}
	old, e := loadDomain(o)
	exists := e == nil
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	r, e := edit(old, exists)
	if e != nil {
		return e
	}
	return writeDomain(r)
}

// Evidence only accumulates. An identity can be added, never replaced or erased.
func mergeDomain(old, next domainRecord) (domainRecord, error) {
	if old.Ownership != next.Ownership || old.Version != next.Version {
		return old, fmt.Errorf("ownership changed during ledger update")
	}
	for _, pair := range []struct{ old, next **processID }{
		{&old.Supervisor, &next.Supervisor}, {&old.Helper, &next.Helper}, {&old.Physical, &next.Physical},
	} {
		if *pair.old != nil && *pair.next != nil && **pair.old != **pair.next {
			return old, fmt.Errorf("immutable ownership identity changed")
		}
		if *pair.old == nil {
			*pair.old = *pair.next
		}
	}
	old.BootDispatched = old.BootDispatched || next.BootDispatched
	return old, nil
}

func saveDomain(r domainRecord) error {
	return updateDomain(r.Ownership, func(old domainRecord, exists bool) (domainRecord, error) {
		if !exists {
			return r, nil
		}
		if old.Fencing || old.Fenced {
			return old, fmt.Errorf("ownership writers fenced")
		}
		return mergeDomain(old, r)
	})
}

// beginFencing atomically excludes further Start writes and captures all durable
// evidence that preceded the stop marker. A Boot RPC already authorized by that
// evidence remains uncertain until physical identity is independently observed.
func beginFencing(r domainRecord) (domainRecord, error) {
	var latest domainRecord
	e := updateDomain(r.Ownership, func(old domainRecord, exists bool) (domainRecord, error) {
		if !exists {
			return old, fmt.Errorf("missing ownership ledger during fencing")
		}
		var err error
		latest, err = mergeDomain(old, r)
		if err != nil {
			return old, err
		}
		latest.Fencing = true
		return latest, nil
	})
	return latest, e
}

func finishFencing(proven domainRecord) error {
	return updateDomain(proven.Ownership, func(latest domainRecord, exists bool) (domainRecord, error) {
		if !exists || !latest.Fencing {
			return latest, fmt.Errorf("ownership fencing lost")
		}
		// A concurrent recovery may have added physical evidence. It must itself
		// be fenced and checked before this caller can publish successful absence.
		if latest.BootDispatched != proven.BootDispatched || !sameIdentity(latest.Supervisor, proven.Supervisor) || !sameIdentity(latest.Helper, proven.Helper) || !sameIdentity(latest.Physical, proven.Physical) {
			return latest, fmt.Errorf("ownership evidence advanced during termination")
		}
		if latest.BootDispatched && latest.Physical == nil {
			return latest, fmt.Errorf("unacknowledged launch: late physical creation cannot be excluded")
		}
		latest.Fenced = true
		return latest, nil
	})
}
func sameIdentity(a, b *processID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}
func writeDomain(r domainRecord) error {
	b, e := json.Marshal(r)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(r.Ownership.Directory, "pending-")
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	e = errors.Join(e, f.Sync(), f.Close())
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), filepath.Join(r.Ownership.Directory, "domain.json")); e != nil {
		return e
	}
	d, e := os.Open(r.Ownership.Directory)
	if e != nil {
		return e
	}
	return errors.Join(d.Sync(), d.Close())
}
func loadDomain(o desktopvm.Ownership) (domainRecord, error) {
	var r domainRecord
	if e := validateDirectory(o.Directory); e != nil {
		return r, e
	}
	f, e := os.OpenFile(filepath.Join(o.Directory, "domain.json"), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if e != nil {
		return r, e
	}
	defer closeLogged(f)
	st, e := f.Stat()
	if e != nil {
		return r, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 64<<10 {
		return r, fmt.Errorf("invalid domain ledger")
	}
	e = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&r)
	if e != nil {
		return r, e
	}
	if r.Version != 1 || r.Ownership != o || o.Token == "" || o.Handle == "" {
		return r, fmt.Errorf("ownership token/path mismatch")
	}
	return r, nil
}
func physicalFiles(ctx context.Context, pid int) ([]string, error) {
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(bounded, "/usr/sbin/lsof", "-n", "-P", "-Fpn", "-p", strconv.Itoa(pid))
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	out, e := cmd.Output()
	if diagnostics.Len() != 0 {
		return nil, fmt.Errorf("physical file enumeration emitted diagnostics: %w", e)
	}
	if e != nil {
		return nil, fmt.Errorf("physical file enumeration failed: %w", e)
	}
	var files []string
	seen := false
	for _, s := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(s, "p") {
			if s != "p"+strconv.Itoa(pid) {
				return nil, fmt.Errorf("unexpected physical PID")
			}
			seen = true
		}
		if strings.HasPrefix(s, "n") {
			files = append(files, s[1:])
		}
	}
	if !seen {
		return nil, fmt.Errorf("physical file enumeration incomplete")
	}
	return files, nil
}
func discoverPhysical(ctx context.Context, o desktopvm.Ownership) ([]processID, error) {
	return discoverPhysicalPaths(ctx, filepath.Join(o.Directory, "disk.raw"), filepath.Join(o.Directory, "efi.vars"))
}

func discoverPhysicalPaths(ctx context.Context, disk, efi string) ([]processID, error) {
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(bounded, "/usr/bin/pgrep", "-x", physicalExecutable)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	out, e := cmd.Output()
	if diagnostics.Len() != 0 {
		return nil, fmt.Errorf("physical process enumeration emitted diagnostics: %w", e)
	}
	if e != nil {
		var ee *exec.ExitError
		if errors.As(e, &ee) && ee.ExitCode() == 1 && len(out) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("physical enumeration uncertain: %w", e)
	}
	var result []processID
	for _, s := range strings.Fields(string(out)) {
		pid, e := strconv.Atoi(s)
		if e != nil || pid <= 1 {
			return nil, fmt.Errorf("malformed physical PID")
		}
		before, e := processIdentity(pid)
		if errors.Is(e, syscall.ESRCH) {
			continue
		}
		if e != nil {
			return nil, e
		}
		files, e := physicalFiles(ctx, pid)
		if e != nil {
			gone, ge := identityAbsent(before)
			if ge == nil && gone {
				continue
			}
			return nil, errors.Join(e, ge)
		}
		candidate, e := physicalCandidate(files, disk, efi)
		if e != nil {
			return nil, e
		}
		if !candidate {
			continue
		}
		if filepath.Base(before.Executable) != physicalExecutable {
			return nil, fmt.Errorf("unrelated physical executable")
		}
		after, e := processIdentity(pid)
		if e != nil || after != before {
			return nil, fmt.Errorf("physical identity changed during enumeration: %w", e)
		}
		result = append(result, before)
	}
	return result, nil
}
func reapDomain(ctx context.Context, o desktopvm.Ownership) error {
	r, e := loadDomain(o)
	if os.IsNotExist(e) {
		if _, de := os.Lstat(o.Directory); os.IsNotExist(de) {
			return nil
		}
	}
	if e != nil {
		return e
	}
	return terminateDomain(ctx, r)
}
func terminateDomain(ctx context.Context, r domainRecord) error {
	return terminateDomainWith(ctx, r, terminationOps{signalIdentity, identityAbsent, discoverPhysical, signalPhysical})
}

func terminateDomainWith(ctx context.Context, r domainRecord, ops terminationOps) error {
	// A concurrent owned ledger write can briefly hold domain.lock after the
	// actors have been signalled. Keep retrying only that lock contention, and
	// never beyond the caller's containment deadline. Every attempt rechecks
	// process birth identities and the durable fencing record.
	var lockContentionSince time.Time
	for {
		err := terminateDomainUsing(ctx, r, ops)
		if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		if lockContentionSince.IsZero() {
			lockContentionSince = time.Now()
		} else if time.Since(lockContentionSince) >= 4*time.Second {
			return fmt.Errorf("owned domain ledger lock remained busy: %w", err)
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

type terminationOps struct {
	signal   func(processID, syscall.Signal) error
	absent   func(processID) (bool, error)
	discover func(context.Context, desktopvm.Ownership) ([]processID, error)
	physical func(context.Context, desktopvm.Ownership, processID) error
}

// Signal known actors before any ledger I/O; contention cannot delay the kill.
// Repeat after capturing the durable stop marker to include actors added since
// the caller's first snapshot. The self-supervisor is excluded only by exact birth.
func signalDomainActors(ctx context.Context, r domainRecord, ops terminationOps) (bool, error) {
	selfSupervisor := false
	if r.Supervisor != nil && r.Supervisor.PID == os.Getpid() {
		current, err := processIdentity(os.Getpid())
		if err != nil {
			return false, err
		}
		if current != *r.Supervisor {
			return false, fmt.Errorf("supervisor identity mismatch; refusing PID reuse")
		}
		selfSupervisor = true
	}
	// Fence every process that can still write the ownership ledger. The running
	// supervisor never signals itself; recovery callers terminate it independently.
	if r.Supervisor != nil && !selfSupervisor {
		if e := ops.signal(*r.Supervisor, syscall.SIGKILL); e != nil {
			return false, e
		}
	}
	// Kill the exact helper before filesystem writes or enumeration, fencing Start.
	if r.Helper != nil {
		if e := ops.signal(*r.Helper, syscall.SIGKILL); e != nil {
			return false, e
		}
	}
	if r.Physical != nil {
		if e := ops.physical(ctx, r.Ownership, *r.Physical); e != nil {
			return false, e
		}
	}
	return selfSupervisor, nil
}
func terminateDomainUsing(ctx context.Context, r domainRecord, ops terminationOps) error {
	if _, err := signalDomainActors(ctx, r, ops); err != nil {
		return err
	}
	var err error
	r, err = beginFencing(r)
	if err != nil {
		return err
	}
	selfSupervisor, err := signalDomainActors(ctx, r, ops)
	if err != nil {
		return err
	}

	// A dispatched but unacknowledged XPC launch can materialize after helper loss.
	// Reap observed owned processes, but never call an empty scan proof in this state.
	uncertain := r.BootDispatched && r.Physical == nil
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		ids, e := ops.discover(ctx, r.Ownership)
		if e != nil {
			return e
		}
		for _, id := range ids {
			if e := ops.physical(ctx, r.Ownership, id); e != nil {
				return e
			}
		}
		helperGone := r.Helper == nil
		if r.Helper != nil {
			helperGone, e = ops.absent(*r.Helper)
			if e != nil {
				return e
			}
		}
		physicalGone := r.Physical == nil
		if r.Physical != nil {
			physicalGone, e = ops.absent(*r.Physical)
			if e != nil {
				return e
			}
		}
		supervisorGone := true
		if r.Supervisor != nil && !selfSupervisor {
			supervisorGone, e = ops.absent(*r.Supervisor)
			if e != nil {
				return e
			}
		}
		if len(ids) == 0 && helperGone && physicalGone && supervisorGone {
			if uncertain {
				return fmt.Errorf("unacknowledged launch: late physical creation cannot be excluded")
			}
			return finishFencing(r)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
func signalPhysical(ctx context.Context, o desktopvm.Ownership, id processID) error {
	gone, e := identityAbsent(id)
	if e != nil || gone {
		return e
	}
	files, e := physicalFiles(ctx, id.PID)
	if e != nil {
		// The other watchdog may have killed this exact process during lsof.
		gone, absenceErr := identityAbsent(id)
		if absenceErr == nil && gone {
			return nil
		}
		return errors.Join(e, absenceErr)
	}
	if filepath.Base(id.Executable) != physicalExecutable {
		return fmt.Errorf("unrelated physical identity")
	}
	if e = validateAcknowledgedFiles(files); e != nil {
		return e
	}
	return signalIdentity(id, syscall.SIGKILL)
}
