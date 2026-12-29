//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReducedProfileRejectsInvocationBeforeAPI(t *testing.T) {
	for _, profile := range []nativeStorageProfile{0, nativeStorageControlOnly, 99} {
		h := &nativeHarness{profile: profile, support: "/does-not-exist-no-kubeconfig"}
		c, err := h.newInvocationAPI()
		require.ErrorContains(t, err, "combined storage profile")
		require.Nil(t, c)
	}
	h := &nativeHarness{profile: nativeStorageCombined, support: "/does-not-exist-no-kubeconfig"}
	_, err := h.newInvocationAPI()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "combined storage profile")
}

// The opened source, not a later path lookup, must define the prepared bytes.
func TestPreparedResourceStagingPinsSourceAndRejectsUnsafeOutput(t *testing.T) {
	for _, tc := range []string{"success", "source_replaced", "corrupt_digest", "ceiling", "occupied", "symlink"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "source")
			dst := filepath.Join(dir, "destination")
			require.NoError(t, os.WriteFile(src, []byte("pristine"), 0600))
			f, err := os.Open(src)
			require.NoError(t, err)
			defer func() { require.NoError(t, f.Close()) }()
			sum := sha256.Sum256([]byte("pristine"))
			digest := hex.EncodeToString(sum[:])
			limit := int64(8)
			switch tc {
			case "source_replaced":
				require.NoError(t, os.Rename(src, src+".old"))
				require.NoError(t, os.WriteFile(src, []byte("foreign!"), 0600))
			case "corrupt_digest":
				digest = strings.Repeat("0", 64)
			case "ceiling":
				limit = 7
			case "occupied":
				require.NoError(t, os.WriteFile(dst, []byte("foreign"), 0600))
			case "symlink":
				require.NoError(t, os.WriteFile(dst+".foreign", []byte("foreign"), 0600))
				require.NoError(t, os.Symlink(dst+".foreign", dst))
			}
			err = stagePreparedResource(f, dst, limit, digest, 0600)
			if tc == "success" || tc == "source_replaced" {
				require.NoError(t, err)
				data, err := os.ReadFile(dst)
				require.NoError(t, err)
				require.Equal(t, "pristine", string(data))
				st, err := os.Stat(dst)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0600), st.Mode().Perm())
				original, err := f.Stat()
				require.NoError(t, err)
				require.False(t, os.SameFile(original, st))
				require.NoError(t, os.WriteFile(dst, []byte("mutated!"), 0600))
				data = make([]byte, 8)
				_, err = f.ReadAt(data, 0)
				require.NoError(t, err)
				require.Equal(t, "pristine", string(data))
			} else {
				require.Error(t, err)
				if tc == "occupied" || tc == "symlink" {
					data, err := os.ReadFile(dst)
					require.NoError(t, err)
					require.Equal(t, "foreign", string(data))
				}
			}
		})
	}
}

func TestLifecycleStorageCleanupPreservesFailureObservations(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			h := lifecycleFixture(t)
			h.storageAvailable = func() (int64, error) {
				if failure {
					return 0, errors.New("statfs failed")
				}
				return 30 << 30, nil
			}
			require.NoError(t, h.report.StorageSamples.capture(storageBeforeStage, func() (int64, error) { return 29 << 30, nil }))
			h.done <- nil
			r := &lifecycleRecorder{}
			h.shutdown(r)
			h.finishStorage(r)
			require.Equal(t, int64(29<<30), *h.report.StorageSamples.BeforeStage.AvailableBytes)
			require.Nil(t, h.report.StorageSamples.AfterStage)
			require.Nil(t, h.report.StorageSamples.Ready)
			require.NotNil(t, h.report.StorageSamples.Cleanup)
			if failure {
				require.Nil(t, h.report.StorageSamples.Cleanup.AvailableBytes)
				require.Equal(t, "statfs failed", h.report.StorageSamples.Cleanup.Error)
				require.NotEmpty(t, r.errors)
			} else {
				require.Equal(t, int64(30<<30), *h.report.StorageSamples.Cleanup.AvailableBytes)
				require.Empty(t, r.errors)
			}
			data, err := os.ReadFile(filepath.Join(h.root, "run.json"))
			require.NoError(t, err)
			require.Contains(t, string(data), `"Ready": null`)
		})
	}
}

func TestStartupInventoryRequiresPositivePrivateEmptyJournal(t *testing.T) {
	for _, name := range []string{"empty", "guests_absent", "record", "unknown", "guest", "journal_symlink", "lock_symlink", "guest_symlink", "missing_lock", "public_journal", "unreadable_journal", "unreadable_lock", "missing_journal"} {
		t.Run(name, func(t *testing.T) {
			support := t.TempDir()
			require.NoError(t, os.Chmod(support, 0700))
			journal := filepath.Join(support, "execution-journal")
			guests := journal + "-guests"
			require.NoError(t, os.Mkdir(journal, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(journal, "lock"), nil, 0600))
			require.NoError(t, os.Mkdir(guests, 0700))
			switch name {
			case "guests_absent":
				require.NoError(t, os.Remove(guests))
			case "record":
				require.NoError(t, os.WriteFile(filepath.Join(journal, strings.Repeat("a", 64)+".json"), []byte("synthetic-private-token-never-read"), 0600))
			case "unknown":
				require.NoError(t, os.WriteFile(filepath.Join(journal, "pending-foreign"), nil, 0600))
			case "guest":
				require.NoError(t, os.Mkdir(filepath.Join(guests, "residual"), 0700))
			case "journal_symlink":
				require.NoError(t, os.Rename(journal, journal+".real"))
				require.NoError(t, os.Symlink(journal+".real", journal))
			case "lock_symlink":
				require.NoError(t, os.Remove(filepath.Join(journal, "lock")))
				require.NoError(t, os.Symlink(filepath.Join(support, "foreign"), filepath.Join(journal, "lock")))
			case "guest_symlink":
				require.NoError(t, os.Remove(guests))
				require.NoError(t, os.Symlink(filepath.Join(support, "missing"), guests))
			case "missing_lock":
				require.NoError(t, os.Remove(filepath.Join(journal, "lock")))
			case "public_journal":
				require.NoError(t, os.Chmod(journal, 0755))
			case "unreadable_journal":
				require.NoError(t, os.Chmod(journal, 0))
				defer func() { require.NoError(t, os.Chmod(journal, 0700)) }()
			case "unreadable_lock":
				require.NoError(t, os.Chmod(filepath.Join(journal, "lock"), 0))
			case "missing_journal":
				require.NoError(t, os.Remove(filepath.Join(journal, "lock")))
				require.NoError(t, os.Remove(journal))
			}
			snapshot, err := observeStartupInventory(support)
			require.NotNil(t, snapshot)
			require.NotEmpty(t, snapshot.At)
			if name == "empty" || name == "guests_absent" {
				require.NoError(t, err)
				require.NotNil(t, snapshot.JournalRecords)
				require.Zero(t, *snapshot.JournalRecords)
				require.NotNil(t, snapshot.UnknownEntries)
				require.Zero(t, *snapshot.UnknownEntries)
				require.NotNil(t, snapshot.GuestEntries)
				require.Zero(t, *snapshot.GuestEntries)
				require.Equal(t, name == "guests_absent", *snapshot.GuestsDirectoryAbsent)
			} else {
				require.Error(t, err)
				require.NotEmpty(t, snapshot.Error)
				require.LessOrEqual(t, len(snapshot.Error), 256)
				require.NotContains(t, snapshot.Error, "synthetic-private-token-never-read")
				if name != "record" && name != "unknown" && name != "guest" && name != "guest_symlink" {
					require.Nil(t, snapshot.JournalRecords)
					require.Nil(t, snapshot.UnknownEntries)
					require.Nil(t, snapshot.GuestEntries)
				}
			}
		})
	}
}

func TestStartupInventoryCleanupIsProfileScoped(t *testing.T) {
	for _, profile := range []nativeStorageProfile{nativeStorageControlOnly, nativeStorageCombined} {
		t.Run(fmt.Sprint(profile), func(t *testing.T) {
			h := lifecycleFixture(t)
			h.profile = profile
			h.support = t.TempDir()
			require.NoError(t, os.Chmod(h.support, 0700))
			h.storageAvailable = func() (int64, error) { return 29 << 30, nil }
			journal := filepath.Join(h.support, "execution-journal")
			require.NoError(t, os.Mkdir(journal, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(journal, "lock"), nil, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(journal, strings.Repeat("a", 64)+".json"), nil, 0600))
			h.done <- nil
			r := &lifecycleRecorder{}
			h.shutdown(r)
			h.finishStorage(r)
			require.Nil(t, h.report.StartupInventoryReady, "cleanup must never infer readiness observation")
			if profile == nativeStorageControlOnly {
				require.NotEmpty(t, r.errors)
				require.NotNil(t, h.report.StartupInventoryCleanup)
				require.NotNil(t, h.report.StartupInventoryCleanup.JournalRecords)
				require.Equal(t, 1, *h.report.StartupInventoryCleanup.JournalRecords)
				require.Nil(t, h.report.StartupInventoryCleanup.GuestEntries)
			} else {
				require.Empty(t, r.errors)
				require.Nil(t, h.report.StartupInventoryCleanup)
			}
		})
	}
}
