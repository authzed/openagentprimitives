package desktopvm

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
)

const guestDiagnosticCadence = time.Second

type guestFailureStage uint8

const (
	guestAcquire guestFailureStage = iota + 1
	guestClient
	guestHealth
	guestExec
)

type guestFailureDiagnostic struct {
	Version           uint8
	Stage             guestFailureStage
	Cause             vmguest.FailureClass
	ProtocolAvailable bool
	Protocol          vmguest.ProtocolProgress
	Native            GuestTransportDiagnostics
}

// The native implementation only polls an existing exact-owned cache. Neither
// warming nor failure capture waits for RPC or closes the authority connection.
type guestTransportObserver interface {
	ObserveGuestTransport(Ownership) GuestTransportDiagnostics
}
type guestDiagnostics struct {
	mu      sync.Mutex
	native  GuestTransportDiagnostics
	done    chan struct{}
	failure sync.Once
}

func startGuestDiagnostics(ctx context.Context, observe func() GuestTransportDiagnostics) *guestDiagnostics {
	d := &guestDiagnostics{native: GuestTransportDiagnostics{Unavailable: true, Stale: true}, done: make(chan struct{})}
	if observe == nil {
		close(d.done)
		return d
	}
	d.native = GuestTransportDiagnostics{Pending: true, Stale: true}
	go func() {
		defer close(d.done)
		ticker := time.NewTicker(guestDiagnosticCadence)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			snapshot := observe() // Contract: passive, nonblocking cache poll only.
			d.mu.Lock()
			d.native = snapshot
			d.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return d
}
func (d *guestDiagnostics) join() {
	if d != nil {
		<-d.done
	}
}
func (d *guestDiagnostics) report(stage guestFailureStage, c *vmguest.Client, err error) {
	d.failure.Do(func() {
		d.mu.Lock()
		native := d.native
		d.mu.Unlock()
		if native.SampleTimeKnown {
			now := time.Now().UnixNano()
			native.AgeNanos = max(now-native.SampledUnixNano, 0)
			native.Stale = native.Stale || native.SampledUnixNano > now || native.AgeNanos > int64(2*guestDiagnosticCadence)
		}
		diagnostic := guestFailureDiagnostic{Version: 1, Stage: stage, Cause: vmguest.ClassifyFailure(err), Native: native}
		if c != nil {
			diagnostic.ProtocolAvailable = true
			diagnostic.Protocol = c.ProtocolSnapshot()
		}
		slog.Info("Desktop guest protocol failure", "diagnostic", diagnostic)
	})
}
func (e *guestBinding) reportFailure(stage guestFailureStage, err error) {
	if e.diagnostics == nil {
		return
	}
	e.mu.Lock()
	c := e.client
	e.mu.Unlock()
	e.diagnostics.report(stage, c, err)
}
