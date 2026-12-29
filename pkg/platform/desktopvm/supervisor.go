package desktopvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
)

const StopAllowance = 5 * time.Second

// Supervisor is the containment server core. Run it in the independent process
// described by Provider; constructing it in the broker does not survive SIGKILL.
type Supervisor struct {
	outputBytes, fileBytes int64
	files                  int
	limits                 Limits
	absolute               time.Time
	mu                     sync.Mutex
	worker                 Worker
	verifier               *executionlease.Verifier
	clock                  Clock
	state                  State
	armed, starting        bool
	startDone              chan struct{}
	done                   chan struct{}
	stopOnce               sync.Once
	parent                 io.ReadCloser
}

func NewSupervisor(spec WorkerSpec, w Worker, c Clock) (*Supervisor, error) {
	if w == nil || c == nil || spec.Parent == nil {
		return nil, fmt.Errorf("worker, clock and parent liveness pipe required")
	}
	s := &Supervisor{worker: w, limits: spec.Limits, absolute: spec.AbsoluteExpiry, clock: c, state: State{Phase: Reserved}, startDone: make(chan struct{}), done: make(chan struct{}), parent: spec.Parent, verifier: executionlease.NewVerifierWithClock(spec.Scope, spec.PublicKey, spec.AbsoluteExpiry, c.Now)}
	go func() {
		var b [1]byte
		_, err := spec.Parent.Read(b[:])
		if err == nil {
			err = fmt.Errorf("unexpected parent pipe data")
		}
		s.stop(0, fmt.Errorf("parent disconnected: %w", err))
	}()
	go func() {
		timer := time.NewTicker(10 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-spec.WorkerLost:
				s.stop(0, fmt.Errorf("VM helper lost"))
				return
			case <-timer.C:
				s.mu.Lock()
				armed := s.armed
				s.mu.Unlock()
				if armed && s.verifier.Remaining() <= 0 {
					s.stop(0, fmt.Errorf("execution lease expired"))
					return
				}
			}
		}
	}()
	return s, nil
}
func (s *Supervisor) Challenge() (executionlease.RenewalRequest, error) {
	s.mu.Lock()
	dead := s.state.Revoked || (s.armed && s.verifier.Remaining() <= 0)
	s.mu.Unlock()
	if dead {
		s.stop(0, fmt.Errorf("execution expired or revoked"))
		return executionlease.RenewalRequest{}, fmt.Errorf("execution expired or revoked")
	}
	return s.verifier.Challenge()
}
func (s *Supervisor) Accept(ctx context.Context, g executionlease.Grant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Revoked || (s.armed && s.verifier.Remaining() <= 0) {
		go s.stop(0, fmt.Errorf("execution expired"))
		return fmt.Errorf("execution expired or revoked")
	}
	if err := s.verifier.Accept(ctx, g); err != nil {
		return err
	}
	s.armed = true
	return nil
}
func (s *Supervisor) Start(ctx context.Context, resources Resources) error {
	s.mu.Lock()
	if s.state.Revoked || !s.armed || s.verifier.Remaining() <= 0 {
		s.mu.Unlock()
		return fmt.Errorf("no current execution lease")
	}
	if s.starting {
		s.mu.Unlock()
		return fmt.Errorf("start already dispatched")
	}
	s.starting = true
	s.state.Phase = Starting
	s.mu.Unlock()
	err := s.limits.accepts(ProvisionRequest{Resources: resources, AbsoluteExpiry: s.absolute}, s.clock.Now().Wall)
	if err == nil {
		err = s.worker.Configure(resources)
	}
	if err == nil {
		s.mu.Lock()
		authorized := !s.state.Revoked && s.verifier.Remaining() > 0
		s.mu.Unlock()
		if !authorized {
			err = fmt.Errorf("authorization ended during configuration")
		} else if err = ctx.Err(); err == nil {
			err = s.worker.Start(ctx)
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	s.mu.Lock()
	dead := s.state.Revoked || s.verifier.Remaining() <= 0
	if err == nil && !dead {
		s.state.Phase = Ready
	}
	close(s.startDone)
	s.mu.Unlock()
	if dead || err != nil {
		s.stop(0, errors.Join(err, fmt.Errorf("start failed or revoked")))
		if killErr := s.worker.Kill(); killErr != nil {
			s.fail(killErr)
		}
		return errors.Join(fmt.Errorf("start failed or revoked"), err)
	}
	return nil
}
func (s *Supervisor) Revoke(g uint64) { s.stop(g, nil) }
func (s *Supervisor) stop(g uint64, cause error) {
	s.mu.Lock()
	s.state.Revoked = true
	if s.state.RevokedAt.IsZero() {
		s.state.RevokedAt = s.clock.Now().Wall
	}
	if g > s.state.Generation {
		s.state.Generation = g
	}
	s.verifier.Revoke(g)
	s.mu.Unlock()
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.state.Phase = Stopping
		if cause != nil {
			s.state.Error = cause.Error()
		}
		if !s.starting {
			close(s.startDone)
		}
		s.mu.Unlock()
		go func() {
			// Kill starts before waiting for Start or any persistence. It is not guest shutdown.
			result := make(chan error, 1)
			go func() {
				err := s.worker.Kill()
				<-s.startDone
				if e := s.worker.Kill(); e != nil {
					err = errors.Join(err, e)
				}
				if err == nil {
					err = s.worker.Wait()
				}
				result <- err
			}()
			began := s.clock.Now().Monotonic
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case err := <-result:
					if err != nil {
						s.fail(err)
					} else {
						s.mu.Lock()
						s.state.Phase = Terminated
						s.state.TerminatedAt = s.clock.Now().Wall
						s.mu.Unlock()
					}
					if err := s.parent.Close(); err != nil {
						s.fail(err)
					}
					close(s.done)
					return
				case <-ticker.C:
					if s.clock.Now().Monotonic-began >= StopAllowance {
						s.fail(fmt.Errorf("physical termination unconfirmed after stop allowance"))
						if err := s.parent.Close(); err != nil {
							s.fail(err)
						}
						close(s.done)
						return
					}
				}
			}
		}()
	})
}
func (s *Supervisor) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Phase = Failed
	s.state.Error = errors.Join(errors.New(s.state.Error), err).Error()
}
func (s *Supervisor) Snapshot() State {
	s.mu.Lock()
	expired := s.armed && !s.state.Revoked && s.verifier.Remaining() <= 0
	s.mu.Unlock()
	if expired {
		s.stop(0, fmt.Errorf("execution lease expired"))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}
func (s *Supervisor) Await(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		st := s.Snapshot()
		if st.TerminatedAt.IsZero() {
			return fmt.Errorf("physical termination uncertain: %s", st.Error)
		}
		return nil
	}
}

// ReserveOutput and ReserveFile charge before allocation, buffering or transfer.
// Reservations are never refunded. Both directions of file transfer share the
// total byte/count ceiling; stdout and stderr share the output ceiling.
func (s *Supervisor) ReserveOutput(n int64) error { return s.reserve(n, false) }
func (s *Supervisor) ReserveFile(n int64) error   { return s.reserve(n, true) }
func (s *Supervisor) reserve(n int64, file bool) error {
	s.mu.Lock()
	if s.state.Revoked || s.state.Phase != Ready || s.verifier.Remaining() <= 0 {
		s.mu.Unlock()
		s.stop(0, fmt.Errorf("I/O without current execution authority"))
		return fmt.Errorf("execution not authorized")
	}
	exceeded := n < 0
	if file {
		exceeded = exceeded || n > s.limits.FileBytes-s.fileBytes || s.files >= s.limits.Files
	} else {
		exceeded = exceeded || n > s.limits.OutputBytes-s.outputBytes
	}
	if exceeded {
		s.mu.Unlock()
		s.stop(0, fmt.Errorf("host I/O ceiling exceeded"))
		return fmt.Errorf("host I/O ceiling exceeded")
	}
	if file {
		s.fileBytes += n
		s.files++
	} else {
		s.outputBytes += n
	}
	s.mu.Unlock()
	return nil
}

// AuthorizationDeadline is the current authorization end in Clock's monotonic
// coordinate. Cross-process users MUST use a shared same-boot host clock, never
// systemClock's process-relative origin. Sampling before Remaining deliberately
// underestimates the deadline; transport delay cannot buy new authorization.
func (s *Supervisor) AuthorizationDeadline() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.armed || s.state.Revoked {
		return 0
	}
	before := s.clock.Now().Monotonic
	remaining := s.verifier.Remaining()
	if remaining <= 0 {
		return 0
	}
	return before + remaining
}

// PowerEntryObservation is a diagnostic witness, never an authorization input.
type PowerEntryObservation struct {
	State          State
	At             executionlease.ClockReading
	AuthorityValid bool
}

// ObservePowerEntry keeps state and authority at one clock point in the existing
// Supervisor -> Verifier lock order. It cannot trigger an expiry stop.
func (s *Supervisor) ObservePowerEntry() PowerEntryObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.verifier.ObserveAuthority()
	return PowerEntryObservation{State: s.state, At: a.At, AuthorityValid: s.armed && !s.state.Revoked && a.Valid}
}
