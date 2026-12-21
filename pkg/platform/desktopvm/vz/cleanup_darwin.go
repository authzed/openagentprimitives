//go:build darwin && arm64 && cgo

package vz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"golang.org/x/sys/unix"
)

const maxCleanupSnapshotBytes = 64 << 10

func validateCleanupFile(st unix.Stat_t) error {
	if st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size < 0 || st.Size > maxCleanupSnapshotBytes {
		return fmt.Errorf("cleanup artifact must be private, regular, single-link, current-user-owned and bounded")
	}
	return nil
}

func openCleanupFile(o desktopvm.Ownership, name string, flags int) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(o.Directory, name), flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(int(file.Fd()), &st); err == nil {
		err = validateCleanupFile(st)
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func closeCleanupLocks(locks []*os.File) error {
	var err error
	for i := len(locks) - 1; i >= 0; i-- {
		err = errors.Join(err, locks[i].Close())
	}
	return err
}

// Reap has already fenced and confirmed absence of the recorded actors. Hold
// both stable locks as well: recovery may hold reaper.lock before its identity
// is committed, and every domain journal writer holds domain.lock.
func lockCleanupDomain(o desktopvm.Ownership) ([]*os.File, error) {
	if err := validateDirectory(o.Directory); err != nil {
		return nil, err
	}
	var locks []*os.File
	for _, name := range []string{"domain.lock", "reaper.lock"} {
		flags := os.O_RDWR
		if name == "reaper.lock" {
			flags |= os.O_CREATE
		}
		lock, err := openCleanupFile(o, name, flags)
		if err != nil {
			return nil, errors.Join(err, closeCleanupLocks(locks))
		}
		locks = append(locks, lock)
		if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
			err = validateCleanupLockPath(lock)
		}
		if err != nil {
			return nil, errors.Join(err, closeCleanupLocks(locks))
		}
	}
	return locks, nil
}

func lockCleanupDomainWithRetry(ctx context.Context, o desktopvm.Ownership) ([]*os.File, error) {
	var lockContentionSince time.Time
	for {
		locks, err := lockCleanupDomain(o)
		if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) {
			return locks, err
		}
		if lockContentionSince.IsZero() {
			lockContentionSince = time.Now()
		} else if time.Since(lockContentionSince) >= 4*time.Second {
			return nil, fmt.Errorf("owned cleanup lock remained busy: %w", err)
		}
		if ctx.Err() != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

func pendingDomainName(name string) bool {
	suffix, ok := strings.CutPrefix(name, "pending-")
	if !ok || suffix == "" {
		return false
	}
	value, err := strconv.ParseUint(suffix, 10, 32)
	// os.CreateTemp uses a canonical decimal uint32 suffix, never an arbitrary
	// user-selected name, sign, leading zeroes or path component.
	return err == nil && strconv.FormatUint(value, 10) == suffix
}

// A killed writer can leave a fully written file before atomic rename. Only
// snapshots whose evidence is already contained in the final fenced journal
// are disposable. Incomplete or unrecognized records remain recovery evidence.
func validatePendingDomain(o desktopvm.Ownership, name string, final domainRecord) (err error) {
	if !pendingDomainName(name) {
		return fmt.Errorf("not a generated domain temporary name")
	}
	file, err := openCleanupFile(o, name, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, maxCleanupSnapshotBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxCleanupSnapshotBytes {
		return fmt.Errorf("domain temporary exceeds bound")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var pending domainRecord
	if err = decoder.Decode(&pending); err != nil {
		return err
	}
	var extra any
	if err = decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("domain temporary contains an extra JSON value")
		}
		return fmt.Errorf("domain temporary has an invalid JSON tail: %w", err)
	}
	// writeDomain emits exactly json.Marshal(domainRecord). Canonical equality
	// also rejects omitted fields and duplicate keys hidden by decoder defaults.
	canonical, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, canonical) {
		return fmt.Errorf("domain temporary is not a complete canonical snapshot")
	}
	if !final.Fenced || pending.Version != 1 || pending.Version != final.Version || pending.Ownership != o || pending.Ownership != final.Ownership {
		return fmt.Errorf("domain temporary ownership or final fencing mismatch")
	}
	for _, pair := range []struct{ pending, final *processID }{{pending.Supervisor, final.Supervisor}, {pending.Helper, final.Helper}, {pending.Physical, final.Physical}} {
		if pair.pending != nil && !sameIdentity(pair.pending, pair.final) {
			return fmt.Errorf("domain temporary contains uncommitted actor evidence")
		}
	}
	if pending.BootDispatched && !final.BootDispatched {
		return fmt.Errorf("domain temporary contains uncommitted boot evidence")
	}
	return nil
}

// The held inode must still be the stable named lock; an exchanged path does
// not prove exclusion of writers opening the replacement.
func validateCleanupLockPath(lock *os.File) error {
	var held, named unix.Stat_t
	if err := unix.Fstat(int(lock.Fd()), &held); err != nil {
		return err
	}
	if err := unix.Lstat(lock.Name(), &named); err != nil {
		return err
	}
	if err := validateCleanupFile(held); err != nil {
		return err
	}
	if err := validateCleanupFile(named); err != nil {
		return err
	}
	if held.Dev != named.Dev || held.Ino != named.Ino {
		return fmt.Errorf("cleanup lock path no longer names held inode")
	}
	return nil
}
