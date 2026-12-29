//go:build darwin && arm64 && cgo

package vz

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm/diskimage"
	"github.com/stretchr/testify/require"
)

// Catch observation locks across the operation and premature success publication.
func TestHostStartupBlockedOperationObservable(t *testing.T) {
	var o hostStartupObservation
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() { close(release); <-done }()
	go func() {
		token := o.begin(HostPhaseImageHashRead)
		close(entered)
		<-release
		token.finish(nil, "")
		close(done)
	}()
	<-entered
	snapshots := make(chan HostStartupSnapshot, 1)
	go func() { snapshots <- o.snapshot() }()
	select {
	case s := <-snapshots:
		require.Equal(t, uint8(1), s.Version)
		phase := s.Phases[HostPhaseImageHashRead]
		require.Positive(t, phase.StartedUnixNano)
		require.False(t, phase.Completed)
		require.Zero(t, phase.CompletedUnixNano)
		require.Zero(t, phase.ElapsedNanos)
	case <-time.After(time.Second):
		t.Fatal("snapshot waited for operation")
	}
}

// Catch mixed start/end tuples, mutable publication and duplicate completion.
func TestHostStartupCompletionCoherentAndBounded(t *testing.T) {
	var o hostStartupObservation
	token := o.begin(HostPhaseDiskMaterialize)
	before := o.snapshot()
	token.finish(errors.New("private arbitrary error"), diskimage.Copy)
	after := o.snapshot()
	phase := after.Phases[HostPhaseDiskMaterialize]
	require.True(t, phase.Completed)
	require.True(t, phase.Error)
	require.Positive(t, phase.ElapsedNanos)
	require.GreaterOrEqual(t, phase.CompletedUnixNano, phase.StartedUnixNano)
	require.Equal(t, HostDiskCopy, after.DiskMethod)
	require.False(t, before.Phases[HostPhaseDiskMaterialize].Completed)
	token.finish(nil, diskimage.Clone)
	o.begin(HostPhaseDiskMaterialize).finish(nil, diskimage.Clone)
	o.begin(HostStartupPhase(255)).finish(nil, diskimage.Clone)
	require.Equal(t, after, o.snapshot())
}

// Concurrent readers must only observe whole phase/method completion tuples.
func TestHostStartupConcurrentPublication(t *testing.T) {
	for range 100 {
		var o hostStartupObservation
		token := o.begin(HostPhaseDiskMaterialize)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); token.finish(nil, diskimage.Clone) }()
		for range 100 {
			s := o.snapshot()
			phase := s.Phases[HostPhaseDiskMaterialize]
			if phase.Completed {
				require.Equal(t, HostDiskClone, s.DiskMethod)
				require.Positive(t, phase.ElapsedNanos)
				require.Positive(t, phase.CompletedUnixNano)
			} else {
				require.Equal(t, HostDiskUnknown, s.DiskMethod)
				require.Zero(t, phase.CompletedUnixNano)
			}
		}
		wg.Wait()
	}
	var absent *hostStartupObservation
	absent.begin(HostPhasePrepare).finish(nil, "")
	require.Zero(t, absent.snapshot().Version)
}

// Integrity mismatch must retain successful read evidence but never advance to EFI.
func TestHostStartupDigestMismatchPreservesFailure(t *testing.T) {
	source := filepath.Join(t.TempDir(), "pristine")
	data := []byte("unchanged materialized bytes")
	require.NoError(t, os.WriteFile(source, data, 0600))
	sum := sha256.Sum256([]byte("different bytes"))
	var o hostStartupObservation
	cfg, err := prepareConfigurationObserved(Image{Path: source, SHA256: hex.EncodeToString(sum[:])}, t.TempDir(), desktopvm.Resources{CPUs: 1, MemoryBytes: 512 << 20, DiskBytes: int64(len(data))}, &o)
	require.Nil(t, cfg)
	require.ErrorContains(t, err, "digest mismatch")
	s := o.snapshot()
	require.True(t, s.Phases[HostPhasePrepare].Error)
	require.True(t, s.Phases[HostPhasePrepare].Completed)
	require.True(t, s.Phases[HostPhaseImageHashRead].Completed)
	require.False(t, s.Phases[HostPhaseImageHashRead].Error)
	require.True(t, s.Phases[HostPhaseDiskSyncClose].Completed)
	require.False(t, s.Phases[HostPhaseDiskSyncClose].Error)
	require.Zero(t, s.Phases[HostPhaseFreshEFI].StartedUnixNano)
	require.Zero(t, s.Phases[HostPhaseNativeConstruction].StartedUnixNano)
	require.Contains(t, []HostDiskMethod{HostDiskClone, HostDiskCopy}, s.DiskMethod)
}

func TestHostStartupMaterializationFailureStopsLaterPhases(t *testing.T) {
	source := filepath.Join(t.TempDir(), "pristine")
	data := []byte("source bytes")
	require.NoError(t, os.WriteFile(source, data, 0600))
	sum := sha256.Sum256(data)
	dir := t.TempDir()
	require.NoError(t, os.Symlink(source, filepath.Join(dir, "disk.raw")))
	var o hostStartupObservation
	_, err := prepareConfigurationObserved(Image{Path: source, SHA256: hex.EncodeToString(sum[:])}, dir, desktopvm.Resources{CPUs: 1, MemoryBytes: 512 << 20, DiskBytes: int64(len(data))}, &o)
	require.Error(t, err)
	s := o.snapshot()
	require.True(t, s.Phases[HostPhaseDiskMaterialize].Completed)
	require.True(t, s.Phases[HostPhaseDiskMaterialize].Error)
	require.Equal(t, HostDiskUnknown, s.DiskMethod)
	require.Zero(t, s.Phases[HostPhaseImageHashRead].StartedUnixNano)
	require.True(t, s.Phases[HostPhasePrepare].Error)
	got, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, data, got)
}

// Catch skipping sync/close after a read failure, or dropping their joined errors.
func TestHostStartupMaterializedReadFailureStillCloses(t *testing.T) {
	disk, err := os.CreateTemp(t.TempDir(), "disk")
	require.NoError(t, err)
	require.NoError(t, disk.Close())
	var o hostStartupObservation
	err = validateMaterializedDisk(disk, 1, 1, "unused", &o)
	require.ErrorIs(t, err, os.ErrClosed)
	joined, ok := err.(interface{ Unwrap() []error })
	require.True(t, ok)
	require.Len(t, joined.Unwrap(), 3)
	for i, op := range []string{"read", "sync", "close"} {
		var pathErr *os.PathError
		require.ErrorAs(t, joined.Unwrap()[i], &pathErr)
		require.Equal(t, op, pathErr.Op)
	}
	s := o.snapshot()
	require.True(t, s.Phases[HostPhaseImageHashRead].Error)
	require.True(t, s.Phases[HostPhaseDiskSyncClose].Completed)
	require.True(t, s.Phases[HostPhaseDiskSyncClose].Error)
}

type syncFailureDisk struct {
	*os.File
	syncError error
	closed    bool
}

func (d *syncFailureDisk) Sync() error  { return d.syncError }
func (d *syncFailureDisk) Close() error { d.closed = true; return d.File.Close() }

// A sync error must win over digest mismatch and the owned file must close.
func TestHostStartupSyncFailureRetainsErrorAndCloses(t *testing.T) {
	disk, err := os.CreateTemp(t.TempDir(), "disk")
	require.NoError(t, err)
	_, err = disk.Write([]byte("bytes"))
	require.NoError(t, err)
	failure := errors.New("synthetic sync failure")
	wrapped := &syncFailureDisk{File: disk, syncError: failure}
	var o hostStartupObservation
	err = validateMaterializedDisk(wrapped, 5, 5, "wrong digest", &o)
	require.ErrorIs(t, err, failure)
	require.True(t, wrapped.closed)
	_, err = disk.ReadAt(make([]byte, 1), 0)
	require.ErrorIs(t, err, os.ErrClosed)
	require.False(t, o.snapshot().Phases[HostPhaseImageHashRead].Error)
	require.True(t, o.snapshot().Phases[HostPhaseDiskSyncClose].Error)
}

// Concurrent different phases must not overwrite each other's fixed slots.
func TestHostStartupConcurrentPhaseClaims(t *testing.T) {
	var o hostStartupObservation
	var wg sync.WaitGroup
	for phase := HostStartupPhase(0); phase < HostStartupPhaseCount; phase++ {
		wg.Add(1)
		go func() { defer wg.Done(); token := o.begin(phase); token.finish(nil, diskimage.Clone) }()
	}
	wg.Wait()
	s := o.snapshot()
	for _, phase := range s.Phases {
		require.True(t, phase.Completed)
		require.Positive(t, phase.StartedUnixNano)
		require.Positive(t, phase.ElapsedNanos)
	}
	require.Equal(t, HostDiskClone, s.DiskMethod)
}

func TestHostStartupUnknownMethodDoesNotGuess(t *testing.T) {
	var o hostStartupObservation
	o.begin(HostPhaseDiskMaterialize).finish(nil, diskimage.Method("unknown-dynamic-value"))
	require.Equal(t, HostDiskUnknown, o.snapshot().DiskMethod)
	require.True(t, o.snapshot().Phases[HostPhaseDiskMaterialize].Completed)
}
