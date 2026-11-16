//go:build darwin && arm64 && cgo

package vz

import (
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"sync"
	"time"
)

// PowerStage identifies a point in the real native callback flow.
type PowerStage uint8

const (
	PowerReceived PowerStage = iota + 1
	PowerEntryObserved
	PowerStopConfirmed
	PowerStopFailed
	PowerACKRequested
	PowerACKReturned
	PowerWakeReceived
)

// PowerEvent contains bounded diagnostic evidence, never grants or nonces.
type PowerEvent struct {
	Sequence                     uint64
	Kind                         uint32
	Stage                        PowerStage
	At                           executionlease.ClockReading
	Outcome                      int32
	Entry                        desktopvm.PowerEntryObservation
	Terminal                     desktopvm.State
	OldAuthorityExpiryUpperBound time.Duration
}

// PowerObservation is an independent fixed-capacity copy. Overflow invalidates
// acceptance; callback decisions never depend on this recorder.
type PowerObservation struct {
	Events   [16]PowerEvent
	Count    uint8
	Overflow bool
}
type powerWatch struct {
	s           *desktopvm.Supervisor
	now         func() executionlease.ClockReading
	mu          sync.Mutex
	observation PowerObservation
}

// append holds only the fixed-memory recorder lock, never a supervisor lock or IO.
func (w *powerWatch) append(event PowerEvent) {
	// Trace outcomes are numeric. Free-text supervisor diagnostics may be large
	// or sensitive; retain them only in the existing supervisor diagnostic API.
	event.Entry.State.Error = ""
	event.Terminal.Error = ""
	w.mu.Lock()
	defer w.mu.Unlock()
	if int(w.observation.Count) == len(w.observation.Events) {
		w.observation.Overflow = true
		return
	}
	event.Sequence = uint64(w.observation.Count) + 1
	w.observation.Events[w.observation.Count] = event
	w.observation.Count++
}
func (w *powerWatch) received(kind uint32) {
	stage := PowerReceived
	if kind == powerSystemHasPoweredOn {
		stage = PowerWakeReceived
	}
	w.append(PowerEvent{Kind: kind, Stage: stage, At: w.now()})
}
func (w *powerWatch) stop(kind uint32) error {
	entry := w.s.ObservePowerEntry()
	w.append(PowerEvent{Kind: kind, Stage: PowerEntryObserved, At: entry.At, Entry: entry})
	err := stopForPower(w.s)
	terminal := w.s.Snapshot()
	completed := w.now()
	event := PowerEvent{Kind: kind, At: completed, Terminal: terminal}
	if err != nil {
		event.Stage = PowerStopFailed
		event.Outcome = 1
	} else {
		event.Stage = PowerStopConfirmed
		// Revocation has latched before Await completes. Every pre-revoke grant is
		// bounded by MaxValidity; this deliberately late bound also covers renewals
		// accepted between the historical entry witness and revoke.
		event.OldAuthorityExpiryUpperBound = completed.Monotonic + executionlease.MaxValidity
	}
	w.append(event)
	return err
}
func (w *powerWatch) ackRequested(kind uint32) {
	w.append(PowerEvent{Kind: kind, Stage: PowerACKRequested, At: w.now()})
}
func (w *powerWatch) ackReturned(kind uint32, code int32) {
	w.append(PowerEvent{Kind: kind, Stage: PowerACKReturned, At: w.now(), Outcome: code})
}
func (w *powerWatch) snapshot() PowerObservation {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.observation
}
