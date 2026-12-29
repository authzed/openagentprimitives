//go:build desktopvm

package desktopvm

import (
	"fmt"
	"math"
	"time"
)

type nativeStorageProfile uint8

const (
	nativeStorageInvalid nativeStorageProfile = iota
	nativeStorageControlOnly
	nativeStorageCombined
)

func nativeDiskBudget(profile nativeStorageProfile, controlBytes, experimentBytes int64) (int64, error) {
	if profile != nativeStorageControlOnly && profile != nativeStorageCombined {
		return 0, fmt.Errorf("unknown native storage profile %d", profile)
	}
	if controlBytes <= 0 || experimentBytes < 0 || (profile == nativeStorageCombined && experimentBytes == 0) {
		return 0, fmt.Errorf("invalid native logical image sizes")
	}
	total := controlBytes
	if profile == nativeStorageCombined {
		if experimentBytes > math.MaxInt64-total {
			return 0, fmt.Errorf("native disk budget overflow")
		}
		total += experimentBytes
	}
	const margin int64 = 8 << 30
	if total > math.MaxInt64-margin {
		return 0, fmt.Errorf("native disk budget overflow")
	}
	return total + margin, nil
}
func (p nativeStorageProfile) requireToolCalls() error {
	if p != nativeStorageCombined {
		return fmt.Errorf("ToolCalls require combined storage profile")
	}
	return nil
}

type storagePhase uint8

const (
	storageBeforeStage storagePhase = iota
	storageAfterStage
	storageReady
	storageCleanup
)

// These are whole-volume observations, not exclusive allocation or write quotas.
// A nil phase was never observed; an attempted read failure has a timestamp and
// an error but no available-byte value. Fixed slots bound the report to four reads.
type storageSample struct {
	At             string
	AvailableBytes *int64
	Error          string
}
type storageMeasurements struct{ BeforeStage, AfterStage, Ready, Cleanup *storageSample }

func (m *storageMeasurements) capture(phase storagePhase, read func() (int64, error)) error {
	var slot **storageSample
	switch phase {
	case storageBeforeStage:
		slot = &m.BeforeStage
	case storageAfterStage:
		slot = &m.AfterStage
	case storageReady:
		slot = &m.Ready
	case storageCleanup:
		slot = &m.Cleanup
	default:
		return fmt.Errorf("unknown storage measurement phase")
	}
	if *slot != nil {
		return fmt.Errorf("storage phase already observed")
	}
	sample := &storageSample{At: time.Now().UTC().Format(time.RFC3339Nano)}
	*slot = sample
	available, err := read()
	if err == nil && available < 0 {
		err = fmt.Errorf("negative host available bytes")
	}
	if err != nil {
		sample.Error = err.Error()
		if len(sample.Error) > 256 {
			sample.Error = sample.Error[:256]
		}
		return err
	}
	sample.AvailableBytes = &available
	return nil
}
