//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"fmt"
	apple "github.com/Code-Hex/vz/v3"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"io"
	"log/slog"
	"net/rpc"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type nativeWorker struct {
	transport     transportPoll
	pendingOnce   sync.Once
	pendingDone   chan struct{}
	mu            sync.Mutex
	launch        launch
	record        domainRecord
	resources     desktopvm.Resources
	lease         LeaseUpdate
	helper        *rpc.Client
	parentWrite   *os.File
	data          *os.File
	lost          chan struct{}
	dead, started bool
}

func (w *nativeWorker) Configure(r desktopvm.Resources) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dead || w.started {
		return fmt.Errorf("worker fenced or already started")
	}
	w.resources = r
	return nil
}
func (w *nativeWorker) update(u LeaseUpdate) error {
	w.mu.Lock()
	if w.dead {
		w.mu.Unlock()
		return fmt.Errorf("worker fenced")
	}
	w.lease = u
	c := w.helper
	w.mu.Unlock()
	if c == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return rpcCall(ctx, c, "Helper.Lease", u, &Empty{})
}
func (w *nativeWorker) Start(ctx context.Context) error {
	w.mu.Lock()
	if w.dead || w.started {
		w.mu.Unlock()
		return fmt.Errorf("worker fenced or already started")
	}
	w.started = true
	l := w.launch
	l.Resources = w.resources
	l.Lease = w.lease
	w.mu.Unlock()
	path := filepath.Join(l.Ownership.Directory, "helper.json")
	if e := writeLaunch(path, l); e != nil {
		return e
	}
	read, write, e := os.Pipe()
	if e != nil {
		return e
	}
	w.mu.Lock()
	if w.dead {
		w.mu.Unlock()
		closeLogged(read)
		closeLogged(write)
		return fmt.Errorf("worker fenced")
	}
	w.parentWrite = write
	w.mu.Unlock()
	cmd, c, e := spawn(l, "helper", path, read, w.data, nil)
	closeLogged(w.data) // only the helper retains the data endpoint after handoff
	closeLogged(read)
	if e != nil {
		return e
	}
	id, e := processIdentity(cmd.Process.Pid)
	if e != nil {
		closeLogged(c)
		closeLogged(write)
		return e
	}
	w.mu.Lock()
	w.helper = c
	w.record.Helper = &id
	r := w.record
	dead := w.dead
	latest := w.lease
	w.mu.Unlock()
	go func() {
		e := cmd.Wait()
		if e != nil {
			slog.Info("VM helper exited", "error", e)
		}
		close(w.lost)
		closeLogged(c)
	}()
	if dead {
		return w.Kill()
	}
	if e = saveDomain(r); e != nil {
		return e
	}
	if latest.Sequence > l.Lease.Sequence {
		if e = rpcCall(ctx, c, "Helper.Lease", latest, &Empty{}); e != nil {
			return e
		}
	}
	if e = rpcCall(ctx, c, "Helper.Prepare", Empty{}, &Empty{}); e != nil {
		return e
	}
	w.mu.Lock()
	if w.dead {
		w.mu.Unlock()
		return fmt.Errorf("worker fenced before boot")
	}
	w.record.BootDispatched = true
	r = w.record
	w.mu.Unlock()
	if e = saveDomain(r); e != nil {
		return e
	}
	w.mu.Lock()
	dead = w.dead
	w.mu.Unlock()
	if dead {
		return fmt.Errorf("worker fenced before boot")
	}
	if e = rpcCall(ctx, c, "Helper.Boot", Empty{}, &Empty{}); e != nil {
		return e
	}
	ids, e := discoverPhysical(ctx, l.Ownership)
	if e != nil {
		return e
	}
	if len(ids) != 1 {
		return fmt.Errorf("expected exactly one owned physical VM, found %d", len(ids))
	}
	w.mu.Lock()
	w.record.Physical = &ids[0]
	r = w.record
	dead = w.dead
	w.mu.Unlock()
	if e = saveDomain(r); e != nil {
		return e
	}
	if dead {
		return fmt.Errorf("worker revoked before ownership acknowledgement")
	}
	// Only the independent supervisor can send this ACK, after it has observed and
	// durably pinned the physical process. No guest data flows before this point.
	return rpcCall(ctx, c, "Helper.Connect", ids[0], &Empty{})
}
func (w *nativeWorker) Stop(context.Context) error { return w.Kill() }
func (w *nativeWorker) Kill() error {
	w.mu.Lock()
	w.dead = true
	r := w.record
	write := w.parentWrite
	w.mu.Unlock()
	if write != nil {
		closeLogged(write)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	e := terminateDomain(ctx, r)
	if e != nil {
		w.beginRecovery()
	}
	return e
}
func (w *nativeWorker) Wait() error {
	w.mu.Lock()
	r := w.record
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	e := terminateDomain(ctx, r)
	if e != nil {
		w.beginRecovery()
	}
	return e
}

type supervisorRPC struct {
	power    *powerWatch
	s        *desktopvm.Supervisor
	w        *nativeWorker
	clock    hostClock
	mu       sync.Mutex
	sequence uint64
}

func (s *supervisorRPC) Ping(Empty, *Empty) error { return nil }

// This observation neither invokes supervisor authority nor waits for helper IO.
func (s *supervisorRPC) TransportSnapshot(_ Empty, r *TransportObservation) error {
	s.w.mu.Lock()
	c := s.w.helper
	s.w.mu.Unlock()
	*r = s.w.transport.helper(c)
	return nil
}
func (s *supervisorRPC) Challenge(_ Empty, r *executionlease.RenewalRequest) error {
	v, e := s.s.Challenge()
	*r = v
	return e
}
func (s *supervisorRPC) Accept(g executionlease.Grant, _ *Empty) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.s.Accept(context.Background(), g); e != nil {
		return e
	}
	s.sequence++
	e := s.w.update(LeaseUpdate{Boot: s.clock.Boot, Deadline: min(s.s.AuthorizationDeadline(), s.w.launch.Absolute), Sequence: s.sequence})
	if e != nil {
		s.s.Revoke(0)
	}
	return e
}
func (s *supervisorRPC) Start(r desktopvm.Resources, _ *Empty) error {
	return s.s.Start(context.Background(), r)
}
func (s *supervisorRPC) Revoke(g uint64, _ *Empty) error            { s.s.Revoke(g); return nil }
func (s *supervisorRPC) Snapshot(_ Empty, r *desktopvm.State) error { *r = s.s.Snapshot(); return nil }
func (s *supervisorRPC) Await(Empty, *Empty) error                  { return s.s.Await(context.Background()) }
func (s *supervisorRPC) ReserveOutput(n int64, _ *Empty) error      { return s.s.ReserveOutput(n) }
func (s *supervisorRPC) ReserveFile(n int64, _ *Empty) error        { return s.s.ReserveFile(n) }

// RunProcess serves the inherited private control socket (FD3), parent liveness
// pipe (FD4), and a separate bounded-copy guest stream (FD5). It never executes
// experiment commands on macOS. Only apvmguest inside Linux interprets commands.
func RunProcess(role, path string) error {
	diagnostics := newStartupEmitter(role)
	diagnostics.mark(startupReadLaunch)
	l, e := readLaunch(path, role == "recovery")
	if e != nil {
		return e
	}
	if role == "recovery" {
		return runRecovery(l)
	}
	diagnostics.mark(startupClock)
	clock, e := newHostClock()
	if e != nil {
		return e
	}
	diagnostics.mark(startupControl)
	control, e := fileConn(os.NewFile(3, "control"))
	if e != nil {
		return e
	}
	defer closeLogged(control)
	parent := os.NewFile(4, "parent")
	data := os.NewFile(5, "guest")
	defer closeLogged(data)
	server := rpc.NewServer()
	switch role {
	case "supervisor":
		diagnostics.mark(startupOwnership)
		r, e := loadDomain(l.Ownership)
		if e != nil {
			return e
		}
		diagnostics.mark(startupBirth)
		supervisorID, e := processIdentity(os.Getpid())
		if e != nil {
			return e
		}
		r.Supervisor = &supervisorID
		diagnostics.mark(startupBirthPersist)
		if e = saveDomain(r); e != nil {
			return e
		}
		w := &nativeWorker{launch: l, record: r, data: data, lost: make(chan struct{}), pendingDone: make(chan struct{})}
		diagnostics.mark(startupSupervisor)
		s, e := desktopvm.NewSupervisor(desktopvm.WorkerSpec{Ownership: l.Ownership, Scope: l.Scope, AbsoluteExpiry: l.AbsoluteExpiry, Limits: l.Limits, PublicKey: l.PublicKey, Parent: parent, WorkerLost: w.lost}, w, clock)
		if e != nil {
			return e
		}
		diagnostics.mark(startupPower)
		power, e := watchPower(s, clock)
		if e != nil {
			s.Revoke(0)
			return e
		}
		diagnostics.mark(startupPowerReady)
		api := &supervisorRPC{s: s, w: w, clock: clock, power: power}
		diagnostics.mark(startupRPCRegister)
		if e = server.RegisterName("Supervisor", api); e != nil {
			return e
		}
		go func() {
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for range ticker.C {
				if clock.Now().Monotonic >= l.Absolute {
					s.Revoke(0)
					return
				}
			}
		}()
		diagnostics.mark(startupRPCServe)
		server.ServeConn(control)
		s.Revoke(0)
		ctx, cancel := context.WithTimeout(context.Background(), desktopvm.StopAllowance)
		defer cancel()
		if e = s.Await(ctx); e != nil {
			<-w.beginRecovery()
			return e
		}
		return nil
	case "helper":
		h := &helperRPC{launch: l, data: data, lease: newLocalLease(l.Boot, l.Absolute, func() time.Duration { return clock.Now().Monotonic })}
		if e = h.lease.accept(l.Lease); e != nil {
			return e
		}
		go func() {
			var b [1]byte
			_, e := parent.Read(b[:])
			slog.Info("supervisor liveness ended", "error", e)
			h.terminate()
		}()
		go func() {
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for range ticker.C {
				if !h.lease.valid() {
					h.terminate()
					return
				}
			}
		}()
		if e = server.RegisterName("Helper", h); e != nil {
			return e
		}
		server.ServeConn(control)
		h.terminate()
		return fmt.Errorf("helper control closed")
	default:
		return fmt.Errorf("unsupported VM process role")
	}
}

type helperRPC struct {
	transport                   transportObservation
	hostStartup                 hostStartupObservation
	physical                    *processID
	mu                          sync.Mutex
	launch                      launch
	lease                       *localLease
	vm                          *apple.VirtualMachine
	cfg                         *configuration
	data                        *os.File
	prepared, booted, connected bool
	stopOnce                    sync.Once
}

func (h *helperRPC) Lease(u LeaseUpdate, _ *Empty) error { return h.lease.accept(u) }
func (h *helperRPC) Prepare(Empty, *Empty) (err error) {
	h.mu.Lock()
	if h.prepared {
		h.mu.Unlock()
		return fmt.Errorf("already prepared")
	}
	h.prepared = true
	h.mu.Unlock()
	if !h.lease.valid() {
		return fmt.Errorf("helper lease expired")
	}
	prepare := h.hostStartup.begin(HostPhasePrepare)
	defer func() { prepare.finish(err, "") }()
	c, e := prepareConfigurationObserved(h.launch.Config.Image, h.launch.Ownership.Directory, h.launch.Resources, &h.hostStartup)
	if e != nil {
		return e
	}
	validation := h.hostStartup.begin(HostPhaseConfigurationValidate)
	if ok, e := c.VM.Validate(); e != nil || !ok {
		err := fmt.Errorf("invalid offline VM configuration: %w", e)
		validation.finish(err, "")
		return err
	}
	validation.finish(nil, "")
	construction := h.hostStartup.begin(HostPhaseNativeConstruction)
	vm, e := apple.NewVirtualMachine(c.VM)
	construction.finish(e, "")
	if e != nil {
		return e
	}
	h.mu.Lock()
	h.vm = vm
	h.cfg = c
	h.mu.Unlock()
	return nil
}
func (h *helperRPC) Boot(Empty, *Empty) error {
	h.mu.Lock()
	if h.booted || h.vm == nil {
		h.mu.Unlock()
		return fmt.Errorf("invalid boot state")
	}
	if !h.lease.valid() {
		h.mu.Unlock()
		return fmt.Errorf("helper lease expired before boot")
	}
	h.booted = true
	vm := h.vm
	h.mu.Unlock()
	if e := persistNativeStart(h.launch.Ownership); e != nil {
		return e
	}
	if !h.lease.valid() {
		return fmt.Errorf("helper authorization ended before native start")
	}
	start := h.hostStartup.begin(HostPhaseNativeStart)
	err := vm.Start()
	start.finish(err, "")
	return err
}
func (h *helperRPC) Connect(id processID, _ *Empty) error {
	if !h.lease.valid() {
		return fmt.Errorf("helper lease expired before ownership ACK")
	}
	ids, e := discoverPhysical(context.Background(), h.launch.Ownership)
	if e != nil {
		return e
	}
	if len(ids) != 1 || ids[0] != id {
		return fmt.Errorf("physical ACK mismatch")
	}
	h.mu.Lock()
	if h.connected {
		h.mu.Unlock()
		return fmt.Errorf("guest stream already connected")
	}
	h.connected = true
	h.physical = &id
	vm := h.vm
	h.mu.Unlock()
	go h.bridge(vm)
	return nil
}
func (h *helperRPC) TransportSnapshot(_ Empty, r *TransportSnapshot) error {
	*r = h.transport.snapshot()
	r.HostStartup = h.hostStartup.snapshot()
	return nil
}
func (h *helperRPC) bridge(vm *apple.VirtualMachine) {
	for h.lease.valid() {
		h.transport.connectAttempt()
		conn, e := vm.SocketDevices()[0].Connect(h.launch.Config.VsockPort)
		h.transport.connectResult(e)
		if e != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		guest, e := fileConn(h.data)
		h.transport.fdResult(e)
		if e != nil {
			slog.Info("guest transport failed", "error", e)
			h.terminate()
			return
		}
		var wg sync.WaitGroup
		wg.Add(2)
		copyStream := func(dst io.WriteCloser, src io.Reader, direction *transportDirection) {
			defer wg.Done()
			direction.started.Store(time.Now().UnixNano())
			_, e := io.CopyBuffer(transportCountingWriter{dst, direction}, src, make([]byte, 32<<10))
			direction.complete(e)
			if e != nil {
				slog.Info("guest transport ended", "error", e)
			}
			closeLogged(dst)
		}
		go copyStream(conn, guest, &h.transport.toGuest)
		go copyStream(guest, conn, &h.transport.fromGuest)
		wg.Wait()
		h.terminate()
		return
	}
	h.terminate()
}
func (h *helperRPC) terminate() {
	h.stopOnce.Do(func() {
		h.lease.revoke()
		for {
			h.mu.Lock()
			known := h.physical
			booted := h.booted
			h.mu.Unlock()
			if !booted {
				os.Exit(1)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if known == nil {
				ids, e := discoverPhysical(ctx, h.launch.Ownership)
				if e != nil {
					slog.Error("local physical discovery uncertain", "error", e)
				} else if len(ids) == 1 {
					h.mu.Lock()
					h.physical = &ids[0]
					known = h.physical
					h.mu.Unlock()
				}
			}
			if known != nil {
				e := signalPhysical(ctx, h.launch.Ownership, *known)
				if e != nil {
					slog.Error("local physical kill uncertain", "error", e)
				} else {
					gone, e := identityAbsent(*known)
					if e == nil && gone {
						cancel()
						os.Exit(1)
					}
				}
			}
			cancel()
			// Keep the independent reaper alive for delayed unacknowledged XPC launches.
			// No empty scan is converted into a successful termination claim.
			time.Sleep(100 * time.Millisecond)
		}
	})
}

var _ desktopvm.Worker = (*nativeWorker)(nil)

// reapPending survives broker loss when a launch was dispatched but physical
// ownership could not yet be acknowledged. It never authorizes or resumes work.
func (w *nativeWorker) reapPending() error { return w.reapPendingUsing(nativeRecoveryOps()) }
func (w *nativeWorker) reapPendingUsing(ops recoveryOps) error {
	for {
		w.mu.Lock()
		r := w.record
		w.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if r.Physical == nil {
			ids, e := ops.discover(ctx, r.Ownership)
			if e != nil {
				slog.Error("pending discovery uncertain", "error", e)
			} else if len(ids) == 1 {
				r.Physical = &ids[0]
				r.BootDispatched = true
				w.mu.Lock()
				w.record.Physical = r.Physical
				w.record.BootDispatched = true
				w.mu.Unlock()
			}
		}
		if r.Physical != nil {
			if e := ops.signal(ctx, r.Ownership, *r.Physical); e != nil {
				slog.Error("pending physical kill uncertain", "error", e)
			}
		}
		latest, fenceErr := ops.fence(r)
		if fenceErr != nil {
			slog.Error("pending ownership fencing uncertain", "error", fenceErr)
		} else {
			r = latest
		}
		e := errors.Join(fenceErr, ops.terminate(ctx, r))
		cancel()
		if e == nil {
			return nil
		}
		slog.Error("physical recovery remains uncertain", "error", e)
		if err := ops.pause(); err != nil {
			return err
		}
	}
}

func (w *nativeWorker) beginRecovery() <-chan struct{} {
	w.pendingOnce.Do(func() {
		go func() {
			if e := w.reapPending(); e != nil {
				slog.Error("physical recovery failed", "error", e)
			}
			close(w.pendingDone)
		}()
	})
	return w.pendingDone
}

// PowerSnapshot remains available after revoke and never calls the VM/helper.
func (s *supervisorRPC) PowerSnapshot(_ Empty, r *PowerObservation) error {
	if s.power == nil {
		return fmt.Errorf("power observation unavailable")
	}
	*r = s.power.snapshot()
	return nil
}
