//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func atomicCleanupFixture(t *testing.T, edit func(*domainRecord)) (desktopvm.Ownership, domainRecord) {
	t.Helper()
	dir := filepath.Join(canonicalTemp(t), "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	owner := desktopvm.Ownership{Handle: "attempt", Token: "synthetic-token", Directory: dir}
	r := domainRecord{Version: 1, Ownership: owner, Supervisor: &processID{PID: 100001, Version: 1, Unique: 11, Boot: "test-boot", Executable: "/synthetic-worker"}, Helper: &processID{PID: 100002, Version: 2, Unique: 12, Boot: "test-boot", Executable: "/synthetic-worker"}, Physical: &processID{PID: 100003, Version: 3, Unique: 13, Boot: "test-boot", Executable: physicalExecutable}, BootDispatched: true, Fencing: true, Fenced: true}
	if edit != nil {
		edit(&r)
	}
	require.NoError(t, saveDomain(r))
	return owner, r
}

func atomicCleanupPending(t *testing.T, owner desktopvm.Ownership, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(owner.Directory, name)
	require.NoError(t, os.WriteFile(path, data, 0600))
	return path
}

func atomicCleanupJSON(t *testing.T, record domainRecord) []byte {
	t.Helper()
	data, err := json.Marshal(record)
	require.NoError(t, err)
	return data
}

// Reap's positive actor/physical absence is an explicit injected precondition;
// these tests exercise real artifact validation/deletion without process actions.
func atomicCleanupWithoutProcesses(owner desktopvm.Ownership) error {
	provider := &Provider{}
	return provider.cleanupUsing(context.Background(), owner, func(context.Context, desktopvm.Ownership) error { return nil })
}

func TestCleanupRedundantCompleteDomainSnapshot(t *testing.T) {
	owner, final := atomicCleanupFixture(t, nil)
	pending := final
	pending.Physical = nil
	pending.Fenced = false
	atomicCleanupPending(t, owner, "pending-3786733895", atomicCleanupJSON(t, pending))
	require.NoError(t, atomicCleanupWithoutProcesses(owner))
	_, err := os.Lstat(owner.Directory)
	require.True(t, os.IsNotExist(err))
	require.NoError(t, atomicCleanupWithoutProcesses(owner), "cleanup of the removed owned domain remains idempotent")
}

func TestCleanupPendingPreflightRetainsEveryArtifact(t *testing.T) {
	for _, tc := range []struct {
		name string
		data func(*testing.T, domainRecord) []byte
	}{
		{"empty", func(*testing.T, domainRecord) []byte { return nil }},
		{"truncated", func(t *testing.T, r domainRecord) []byte { data := atomicCleanupJSON(t, r); return data[:len(data)/2] }},
		{"trailing JSON", func(t *testing.T, r domainRecord) []byte { return append(atomicCleanupJSON(t, r), []byte(" {}")...) }},
		{"unknown field", func(t *testing.T, r domainRecord) []byte {
			data := atomicCleanupJSON(t, r)
			return append(data[:len(data)-1], []byte(",\"Unknown\":true}")...)
		}},
		{"missing fields", func(t *testing.T, r domainRecord) []byte {
			data, err := json.Marshal(map[string]any{"Version": r.Version, "Ownership": r.Ownership})
			require.NoError(t, err)
			return data
		}},
		{"duplicate field", func(t *testing.T, r domainRecord) []byte {
			data := atomicCleanupJSON(t, r)
			return append(data[:len(data)-1], []byte(",\"Physical\":null}")...)
		}},
		{"wrong version", func(t *testing.T, r domainRecord) []byte { r.Version = 2; return atomicCleanupJSON(t, r) }},
		{"different owner", func(t *testing.T, r domainRecord) []byte { r.Ownership.Token = "other"; return atomicCleanupJSON(t, r) }},
		{"different supervisor birth", func(t *testing.T, r domainRecord) []byte {
			id := *r.Supervisor
			id.Version++
			r.Supervisor = &id
			return atomicCleanupJSON(t, r)
		}},
		{"different helper birth", func(t *testing.T, r domainRecord) []byte {
			id := *r.Helper
			id.Unique++
			r.Helper = &id
			return atomicCleanupJSON(t, r)
		}},
		{"different physical birth", func(t *testing.T, r domainRecord) []byte {
			id := *r.Physical
			id.Unique++
			r.Physical = &id
			return atomicCleanupJSON(t, r)
		}},
		{"recovery snapshot", func(t *testing.T, r domainRecord) []byte {
			data, err := json.Marshal(recoveryRecord{Version: 1, Ownership: r.Ownership, Process: *r.Supervisor})
			require.NoError(t, err)
			return data
		}},
		{"oversized", func(*testing.T, domainRecord) []byte { return make([]byte, 64<<10+1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, final := atomicCleanupFixture(t, nil)
			original := atomicCleanupJSON(t, final)
			atomicCleanupPending(t, owner, "pending-1", original) // valid candidate must also survive a later rejection
			bad := tc.data(t, final)
			path := atomicCleanupPending(t, owner, "pending-2", bad)
			require.Error(t, atomicCleanupWithoutProcesses(owner))
			for _, name := range []string{"domain.json", "pending-1"} {
				data, err := os.ReadFile(filepath.Join(owner.Directory, name))
				require.NoError(t, err)
				require.Equal(t, original, data)
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, string(bad), string(data))
		})
	}
}

func TestCleanupPendingCannotAddUncommittedLaunchEvidence(t *testing.T) {
	for _, addPhysical := range []bool{false, true} {
		owner, final := atomicCleanupFixture(t, func(r *domainRecord) { r.BootDispatched = false; r.Physical = nil })
		pending := final
		pending.BootDispatched = true
		if addPhysical {
			pending.Physical = &processID{PID: 100004, Version: 4, Unique: 14, Boot: "test-boot", Executable: physicalExecutable}
		}
		path := atomicCleanupPending(t, owner, "pending-3", atomicCleanupJSON(t, pending))
		require.Error(t, atomicCleanupWithoutProcesses(owner))
		_, err := os.Lstat(path)
		require.NoError(t, err)
		latest, err := loadDomain(owner)
		require.NoError(t, err)
		require.Equal(t, final, latest)
	}
}

func TestCleanupPendingRejectsUnsafeFilesAndNames(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "fifo", "directory", "permissions", "invalid suffix", "noncanonical suffix", "overflow suffix"} {
		t.Run(kind, func(t *testing.T) {
			owner, final := atomicCleanupFixture(t, nil)
			data := atomicCleanupJSON(t, final)
			target := filepath.Join(filepath.Dir(owner.Directory), "external-target")
			require.NoError(t, os.WriteFile(target, data, 0600))
			path := filepath.Join(owner.Directory, "pending-4")
			switch kind {
			case "symlink":
				require.NoError(t, os.Symlink(target, path))
			case "hardlink":
				require.NoError(t, os.Link(target, path))
			case "fifo":
				require.NoError(t, unix.Mkfifo(path, 0600))
			case "directory":
				require.NoError(t, os.Mkdir(path, 0700))
			case "permissions":
				atomicCleanupPending(t, owner, "pending-4", data)
				require.NoError(t, os.Chmod(path, 0644))
			case "invalid suffix":
				path = atomicCleanupPending(t, owner, "pending-file", data)
			case "noncanonical suffix":
				path = atomicCleanupPending(t, owner, "pending-04", data)
			case "overflow suffix":
				path = atomicCleanupPending(t, owner, "pending-4294967296", data)
			}
			require.Error(t, atomicCleanupWithoutProcesses(owner))
			_, err := os.Lstat(path)
			require.NoError(t, err)
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, data, got)
			got, err = os.ReadFile(filepath.Join(owner.Directory, "domain.json"))
			require.NoError(t, err)
			require.Equal(t, data, got)
		})
	}
}

func TestCleanupHoldsBothWriterLocksBeforeDeleting(t *testing.T) {
	for _, name := range []string{"domain.lock", "reaper.lock"} {
		t.Run(name, func(t *testing.T) {
			owner, final := atomicCleanupFixture(t, nil)
			lock, err := os.OpenFile(filepath.Join(owner.Directory, name), os.O_CREATE|os.O_RDWR, 0600)
			require.NoError(t, err)
			defer lock.Close()
			require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
			ctx, cancel := context.WithTimeout(context.Background(), 125*time.Millisecond)
			defer cancel()
			provider := &Provider{}
			require.Error(t, provider.cleanupUsing(ctx, owner, func(context.Context, desktopvm.Ownership) error { return nil }))
			data, err := os.ReadFile(filepath.Join(owner.Directory, "domain.json"))
			require.NoError(t, err)
			require.Equal(t, atomicCleanupJSON(t, final), data)
		})
	}
}

func TestCleanupWaitsForTransientOwnedWriterLocks(t *testing.T) {
	for _, name := range []string{"domain.lock", "reaper.lock"} {
		t.Run(name, func(t *testing.T) {
			owner, _ := atomicCleanupFixture(t, nil)
			lock, err := os.OpenFile(filepath.Join(owner.Directory, name), os.O_CREATE|os.O_RDWR, 0600)
			require.NoError(t, err)
			require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				provider := &Provider{}
				done <- provider.cleanupUsing(ctx, owner, func(context.Context, desktopvm.Ownership) error { return nil })
			}()
			select {
			case err = <-done:
				t.Fatalf("cleanup returned before the owned lock was released: %v", err)
			case <-time.After(75 * time.Millisecond):
			}
			require.NoError(t, lock.Close())
			require.NoError(t, <-done)
			_, err = os.Lstat(owner.Directory)
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestCleanupRejectsAliasedWriterLock(t *testing.T) {
	owner, final := atomicCleanupFixture(t, nil)
	target := filepath.Join(filepath.Dir(owner.Directory), "lock-target")
	require.NoError(t, os.WriteFile(target, nil, 0600))
	require.NoError(t, os.Link(target, filepath.Join(owner.Directory, "reaper.lock")))
	require.Error(t, atomicCleanupWithoutProcesses(owner))
	data, err := os.ReadFile(filepath.Join(owner.Directory, "domain.json"))
	require.NoError(t, err)
	require.Equal(t, atomicCleanupJSON(t, final), data)
	_, err = os.Stat(target)
	require.NoError(t, err)
}

func TestCleanupMissingLedgerOrWriterLockIsNotRemovedDomain(t *testing.T) {
	for _, name := range []string{"domain.lock", "domain.json"} {
		t.Run(name, func(t *testing.T) {
			owner, final := atomicCleanupFixture(t, nil)
			evidence := atomicCleanupJSON(t, final)
			path := atomicCleanupPending(t, owner, "pending-5", evidence)
			require.NoError(t, os.Remove(filepath.Join(owner.Directory, name)))
			require.Error(t, atomicCleanupWithoutProcesses(owner))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, evidence, data)
		})
	}
}

func TestCleanupMetadataRequiresExactPrivateOwnership(t *testing.T) {
	valid := unix.Stat_t{Mode: unix.S_IFREG | 0600, Uid: uint32(os.Geteuid()), Nlink: 1, Size: 1}
	require.NoError(t, validateCleanupFile(valid))
	for _, kind := range []string{"other uid", "hardlink", "special", "permissions", "setuid", "oversized"} {
		t.Run(kind, func(t *testing.T) {
			st := valid
			switch kind {
			case "other uid":
				st.Uid ^= 1
			case "hardlink":
				st.Nlink = 2
			case "special":
				st.Mode = unix.S_IFIFO | 0600
			case "permissions":
				st.Mode = unix.S_IFREG | 0644
			case "setuid":
				st.Mode |= unix.S_ISUID
			case "oversized":
				st.Size = 64<<10 + 1
			}
			require.Error(t, validateCleanupFile(st))
		})
	}
}

func TestCleanupRejectsReplacedWriterLock(t *testing.T) {
	owner, _ := atomicCleanupFixture(t, nil)
	locks, err := lockCleanupDomain(owner)
	require.NoError(t, err)
	defer func() { require.NoError(t, closeCleanupLocks(locks)) }()
	path := filepath.Join(owner.Directory, "domain.lock")
	require.NoError(t, os.Rename(path, filepath.Join(owner.Directory, "displaced-lock")))
	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.Error(t, validateCleanupLockPath(locks[0]))
}
