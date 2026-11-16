//go:build darwin && arm64 && cgo

package vz

import (
	"sync/atomic"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm/diskimage"
)

// HostStartupPhase indexes a fixed slot, not a growing event history.
type HostStartupPhase uint8

const (
	HostPhasePrepare HostStartupPhase = iota
	HostPhaseDiskMaterialize
	HostPhaseImageHashRead
	HostPhaseDiskSyncClose
	HostPhaseFreshEFI
	HostPhaseConfigurationAssembly
	HostPhaseConfigurationValidate
	HostPhaseNativeConstruction
	HostPhaseNativeStart
	HostStartupPhaseCount
)

// HostDiskMethod is derived only from diskimage.Create's actual result.
type HostDiskMethod uint8

const (
	HostDiskUnknown HostDiskMethod = iota
	HostDiskClone
	HostDiskCopy
)

type HostStartupPhaseObservation struct {
	StartedUnixNano, CompletedUnixNano, ElapsedNanos int64
	Completed, Error                                 bool
}

// HostStartupSnapshot is passive cached evidence, never readiness or authority.
// Version zero means absent. Slots are published together as an immutable tuple.
// ImageHashRead measures the read/hash operation only; its success does not
// establish verified integrity. Prepare also includes the subsequent digest check.
type HostStartupSnapshot struct {
	Version    uint8
	Phases     [HostStartupPhaseCount]HostStartupPhaseObservation
	DiskMethod HostDiskMethod
}

type hostStartupObservation struct {
	last atomic.Pointer[HostStartupSnapshot]
}
type hostPhaseToken struct {
	owner     *hostStartupObservation
	phase     HostStartupPhase
	start     time.Time
	completed atomic.Bool
}

func (o *hostStartupObservation) snapshot() HostStartupSnapshot {
	if o != nil {
		if s := o.last.Load(); s != nil {
			return *s
		}
	}
	return HostStartupSnapshot{}
}

// Claim each fixed slot once. No observer lock spans an IO or native call.
func (o *hostStartupObservation) begin(phase HostStartupPhase) *hostPhaseToken {
	if o == nil || phase >= HostStartupPhaseCount {
		return nil
	}
	start := time.Now()
	for {
		old := o.last.Load()
		next := HostStartupSnapshot{Version: 1}
		if old != nil {
			next = *old
		}
		if next.Phases[phase].StartedUnixNano != 0 {
			return nil
		}
		next.Phases[phase] = HostStartupPhaseObservation{StartedUnixNano: start.UnixNano()}
		if o.last.CompareAndSwap(old, &next) {
			return &hostPhaseToken{owner: o, phase: phase, start: start}
		}
	}
}

func (t *hostPhaseToken) finish(err error, method diskimage.Method) {
	if t == nil || !t.completed.CompareAndSwap(false, true) {
		return
	}
	end := time.Now()
	for {
		old := t.owner.last.Load()
		next := *old
		next.Phases[t.phase] = HostStartupPhaseObservation{StartedUnixNano: t.start.UnixNano(), CompletedUnixNano: end.UnixNano(), ElapsedNanos: end.Sub(t.start).Nanoseconds(), Completed: true, Error: err != nil}
		if t.phase == HostPhaseDiskMaterialize {
			switch method {
			case diskimage.Clone:
				next.DiskMethod = HostDiskClone
			case diskimage.Copy:
				next.DiskMethod = HostDiskCopy
			default:
				next.DiskMethod = HostDiskUnknown
			}
		}
		if t.owner.last.CompareAndSwap(old, &next) {
			return
		}
	}
}
