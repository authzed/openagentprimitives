package desktopvm

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

const localStopError = "execution disabled by local stop"
const unknownStoppedRecovery = "unknown recovery denied by local stop"

// Distinguish bridge-owned cancellation from the original caller's context.
var errBridgeFenced = errors.New("bridge operation fenced")

type bridgeMode uint8

const (
	bridgeActive bridgeMode = iota
	bridgeStopping
	bridgeCleanupOnly
	bridgeRevoked
)

// bridgeLifecycle is the sole epoch-local mode/result/retirement owner. Its
// mutex never covers filesystem, transport, supervisor, or lifecycle waits.
// Disabled on disk never reconstructs cleanup-only permission.
type bridgeLifecycle struct {
	mu             sync.Mutex
	mode           bridgeMode
	retired        bool
	handlers       map[*bridgeHandler]struct{}
	drained        chan struct{}
	deliveries     map[*attempt]struct{}
	pending        int
	deliveriesDone chan struct{}
}
type bridgeHandler struct {
	method string
	cancel context.CancelCauseFunc
}

func (b *Bridge) enter(parent context.Context) (context.Context, func(), error) {
	return b.enterOperation(parent, "")
}

func (b *Bridge) enterOperation(parent context.Context, method string) (context.Context, func(), error) {
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	b.lifecycle.mu.Lock()
	defer b.lifecycle.mu.Unlock()
	if b.lifecycle.retired || b.lifecycle.mode == bridgeRevoked {
		return nil, nil, fmt.Errorf("execution bridge revoked")
	}
	ctx, cancel := context.WithCancelCause(parent)
	h := &bridgeHandler{method: method, cancel: cancel}
	if b.lifecycle.handlers == nil {
		b.lifecycle.handlers = make(map[*bridgeHandler]struct{})
	}
	b.lifecycle.handlers[h] = struct{}{}
	return ctx, func() {
		cancel(nil)
		b.lifecycle.mu.Lock()
		delete(b.lifecycle.handlers, h)
		b.lifecycle.finishDrainLocked()
		b.lifecycle.mu.Unlock()
	}, nil
}

// FenceInstallation is the nonblocking containment prefix used BEFORE acquiring
// the host lifecycle mutex. Full revocation is absorbing for this binding.
func (b *Bridge) FenceInstallation() { b.fence(false) }
func (b *Bridge) BeginLocalStop()    { b.fence(true) }
func (b *Bridge) fence(local bool) {
	b.lifecycle.mu.Lock()
	if !local {
		b.lifecycle.mode = bridgeRevoked
	} else if b.lifecycle.mode == bridgeActive {
		b.lifecycle.mode = bridgeStopping
	}
	b.cfg.Broker.installationRevoked.Store(true)
	if !local {
		b.cfg.Authority.mu.Lock()
		b.cfg.Authority.revoked = true
		b.cfg.Authority.mu.Unlock()
	}
	// Fence admitted host work synchronously. Cleanup operations and the outer
	// HTTP lifetime remain active until retirement, so stop diagnostics can drain.
	// Cancellation cannot recall an already-submitted worker RPC; independent
	// Revoke delivery and positive termination/cleanup proofs remain mandatory.
	for h := range b.lifecycle.handlers {
		switch h.method {
		case "/challenge", "/grant", "/ensure", "/exec", "/stream", "/put", "/get":
			h.cancel(errBridgeFenced)
		}
	}
	// Cancel guest IO before delivering any potentially blocking control RPC.
	b.guests.Range(func(_, value any) bool { value.(*guestBinding).cancel(); return true })
	// Once retirement has drained, no old work may restart after journal handoff.
	if !b.lifecycle.retired || len(b.lifecycle.handlers) != 0 || b.lifecycle.pending != 0 {
		b.cfg.Broker.live.Range(func(_, value any) bool {
			a := value.(*attempt)
			if _, seen := b.lifecycle.deliveries[a]; seen {
				return true
			}
			if b.lifecycle.deliveries == nil {
				b.lifecycle.deliveries = make(map[*attempt]struct{})
			}
			b.lifecycle.deliveries[a] = struct{}{}
			if b.lifecycle.pending == 0 {
				b.lifecycle.deliveriesDone = make(chan struct{})
			}
			b.lifecycle.pending++
			// One delivery per published attempt, bounded by the broker quota.
			// SupervisorClient.Revoke must bound transport waits; errors remain
			// observable via Snapshot/Await in the subsequent durable cleanup.
			supervisor := a.supervisor
			go func() {
				supervisor.Revoke(0)
				b.lifecycle.mu.Lock()
				b.lifecycle.pending--
				if b.lifecycle.pending == 0 {
					close(b.lifecycle.deliveriesDone)
				}
				b.lifecycle.finishDrainLocked()
				b.lifecycle.mu.Unlock()
			}()
			return true
		})
	}
	b.lifecycle.mu.Unlock()
}

func (l *bridgeLifecycle) finishDrainLocked() {
	if l.retired && len(l.handlers) == 0 && l.pending == 0 && l.drained != nil {
		close(l.drained)
		l.drained = nil
	}
}

func (b *Bridge) waitRevocations(ctx context.Context) error {
	b.lifecycle.mu.Lock()
	done, pending := b.lifecycle.deliveriesDone, b.lifecycle.pending
	b.lifecycle.mu.Unlock()
	if pending == 0 {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *Bridge) CleanupOnly() bool {
	b.lifecycle.mu.Lock()
	defer b.lifecycle.mu.Unlock()
	return b.lifecycle.mode == bridgeCleanupOnly && !b.lifecycle.retired
}
func (b *Bridge) PublishCleanupOnly() error {
	b.lifecycle.mu.Lock()
	defer b.lifecycle.mu.Unlock()
	if b.lifecycle.retired || (b.lifecycle.mode != bridgeStopping && b.lifecycle.mode != bridgeCleanupOnly) {
		return fmt.Errorf("execution bridge revoked")
	}
	b.lifecycle.mode = bridgeCleanupOnly
	return nil
}

// CompleteLocalStop records containment and cleans known attempts. Publication
// is separate: the host must first persist Disabled and freshly validate pins.
func (b *Bridge) CompleteLocalStop(ctx context.Context) error {
	if err := b.waitRevocations(ctx); err != nil {
		return err
	}
	return errors.Join(b.recordRevocation(ctx, "local installation stop"), b.CleanupAll(ctx))
}
func (b *Bridge) operationError(method string) error {
	b.lifecycle.mu.Lock()
	defer b.lifecycle.mu.Unlock()
	return b.operationErrorLocked(method)
}
func (b *Bridge) operationErrorLocked(method string) error {
	if b.lifecycle.retired || b.lifecycle.mode == bridgeRevoked {
		return fmt.Errorf("execution bridge revoked")
	}
	switch method {
	case "/recover", "/revoke", "/destroy", "/status":
		if b.lifecycle.mode == bridgeStopping {
			return fmt.Errorf("execution cleanup transition pending")
		}
	case "/challenge", "/grant", "/ensure", "/exec", "/stream", "/put", "/get":
		if b.lifecycle.mode != bridgeActive {
			return errors.New(localStopError)
		}
	default:
		return fmt.Errorf("unknown bridge operation")
	}
	return nil
}

// Retire excludes new entrants and joins handlers and owned revoke deliveries. The caller
// must bound the drain and retain journal ownership if it cannot prove completion.
func (b *Bridge) Retire(ctx context.Context) error {
	b.FenceInstallation()
	b.lifecycle.mu.Lock()
	b.lifecycle.retired = true
	for h := range b.lifecycle.handlers {
		h.cancel(nil)
	}
	if len(b.lifecycle.handlers) == 0 && b.lifecycle.pending == 0 {
		b.lifecycle.mu.Unlock()
		return nil
	}
	if b.lifecycle.drained == nil {
		b.lifecycle.drained = make(chan struct{})
	}
	drained := b.lifecycle.drained
	b.lifecycle.mu.Unlock()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
