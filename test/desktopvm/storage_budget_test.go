//go:build desktopvm

package desktopvm

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeDiskBudget(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		profile                   nativeStorageProfile
		control, experiment, want int64
	}{
		{"startup", nativeStorageControlOnly, 20 << 30, 12 << 30, 28 << 30},
		{"combined", nativeStorageCombined, 20 << 30, 12 << 30, 40 << 30},
		{"startup_without_experiment", nativeStorageControlOnly, 20 << 30, 0, 28 << 30},
		{"invalid_zero", 0, 20 << 30, 12 << 30, 0}, {"unknown", 99, 20 << 30, 12 << 30, 0},
		{"zero_control", nativeStorageControlOnly, 0, 0, 0}, {"negative_control", nativeStorageCombined, -1, 12 << 30, 0},
		{"zero_experiment", nativeStorageCombined, 20 << 30, 0, 0}, {"negative_experiment", nativeStorageControlOnly, 20 << 30, -1, 0},
		{"control_overflow", nativeStorageControlOnly, math.MaxInt64, 0, 0},
		{"sum_overflow", nativeStorageCombined, math.MaxInt64 - (8 << 30), 12 << 30, 0},
		{"margin_overflow", nativeStorageCombined, math.MaxInt64 - (8 << 30), 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nativeDiskBudget(tc.profile, tc.control, tc.experiment)
			if tc.want == 0 {
				require.Error(t, err)
				require.Zero(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestStorageSamplesPreserveInitialAndMissingPhases(t *testing.T) {
	var report storageMeasurements
	before := time.Now()
	require.NoError(t, report.capture(storageBeforeStage, func() (int64, error) { return 30 << 30, nil }))
	require.Equal(t, int64(30<<30), *report.BeforeStage.AvailableBytes)
	at, err := time.Parse(time.RFC3339Nano, report.BeforeStage.At)
	require.NoError(t, err)
	require.False(t, at.Before(before))
	require.False(t, at.After(time.Now()))
	require.Nil(t, report.AfterStage)
	require.Nil(t, report.Ready)
	require.Nil(t, report.Cleanup)
	require.Error(t, report.capture(storageBeforeStage, func() (int64, error) { t.Fatal("must preserve initial observation"); return 0, nil }))
	require.Equal(t, int64(30<<30), *report.BeforeStage.AvailableBytes)
	require.NoError(t, report.capture(storageAfterStage, func() (int64, error) { return 29 << 30, nil }))
	require.NoError(t, report.capture(storageReady, func() (int64, error) { return 28 << 30, nil }))
	require.NoError(t, report.capture(storageCleanup, func() (int64, error) { return 31 << 30, nil }))
	require.Equal(t, int64(29<<30), *report.AfterStage.AvailableBytes)
	require.Equal(t, int64(28<<30), *report.Ready.AvailableBytes)
	require.Equal(t, int64(31<<30), *report.Cleanup.AvailableBytes)
}

func TestStorageSamplesRejectInvalidObservations(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bytes int64
		err   error
	}{{"negative", -1, nil}, {"read_failure", 42, errors.New(string(make([]byte, 1024)))}} {
		t.Run(tc.name, func(t *testing.T) {
			var report storageMeasurements
			require.Error(t, report.capture(storageReady, func() (int64, error) { return tc.bytes, tc.err }))
			require.NotEmpty(t, report.Ready.At)
			require.Nil(t, report.Ready.AvailableBytes)
			require.NotEmpty(t, report.Ready.Error)
			require.LessOrEqual(t, len(report.Ready.Error), 256)
			require.Nil(t, report.BeforeStage)
			require.Nil(t, report.Cleanup)
		})
	}
	var report storageMeasurements
	require.Error(t, report.capture(storagePhase(99), func() (int64, error) { t.Fatal("unknown phase must not read"); return 0, nil }))
}

func TestStorageSampleZeroFreeIsAnObservation(t *testing.T) {
	var report storageMeasurements
	require.NoError(t, report.capture(storageBeforeStage, func() (int64, error) { return 0, nil }))
	require.NotNil(t, report.BeforeStage.AvailableBytes)
	require.Zero(t, *report.BeforeStage.AvailableBytes)
	require.Empty(t, report.BeforeStage.Error)
}
