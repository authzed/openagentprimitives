//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	apple "github.com/Code-Hex/vz/v3"
	"io"
	"net"
	"net/rpc"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// TransportError contains no dynamic error text. Zero means not observed.
type TransportError uint8

const (
	TransportUnknown TransportError = iota
	TransportOK
	TransportTimeout
	TransportClosed
	TransportCanceled
	TransportIO
)

func transportError(err error) TransportError {
	switch {
	case err == nil:
		return TransportOK
	case errors.Is(err, context.Canceled):
		return TransportCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return TransportTimeout
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed):
		return TransportClosed
	default:
		var e net.Error
		if errors.As(err, &e) && e.Timeout() {
			return TransportTimeout
		}
		return TransportIO
	}
}

// Fixed error types/operations distinguish the native callback from its host
// descriptor conversion. Unknown strings never enter these observations.
type TransportFailureOrigin uint8

const (
	TransportFailureUnknown TransportFailureOrigin = iota
	TransportFailureNative
	TransportFailureSyscall
	TransportFailureNet
	TransportFailureOther
)

type TransportFailureOperation uint8

const (
	TransportOperationUnknown TransportFailureOperation = iota
	TransportOperationNativeConnect
	TransportOperationOwnedDuplicate
	TransportOperationFileConn
	TransportOperationOther
)

type TransportFailureDomain uint8

const (
	TransportDomainUnknown TransportFailureDomain = iota
	TransportDomainVZ
	TransportDomainPOSIX
	TransportDomainCocoa
)

type TransportConnectFailure struct {
	UnixNano    int64
	Origin      TransportFailureOrigin
	Operation   TransportFailureOperation
	Domain      TransportFailureDomain
	NSErrorCode int64
	Errno       uint64
}

func classifyConnectFailure(err error) TransportConnectFailure {
	if err == nil {
		return TransportConnectFailure{}
	}
	f := TransportConnectFailure{Origin: TransportFailureOther, Operation: TransportOperationOther}
	var native *apple.NSError
	var network *net.OpError
	var system *os.SyscallError
	switch {
	case errors.As(err, &native) && native != nil:
		f.Origin = TransportFailureNative
		f.Operation = TransportOperationNativeConnect
		f.NSErrorCode = int64(native.Code)
		switch native.Domain {
		case "VZErrorDomain":
			f.Domain = TransportDomainVZ
		case "NSPOSIXErrorDomain":
			f.Domain = TransportDomainPOSIX
		case "NSCocoaErrorDomain":
			f.Domain = TransportDomainCocoa
		}
	case errors.As(err, &network) && network != nil:
		f.Origin = TransportFailureNet
		if network.Op == "file" {
			f.Operation = TransportOperationFileConn
		}
	case errors.As(err, &system) && system != nil:
		f.Origin = TransportFailureSyscall
		if system.Syscall == "fcntl(F_DUPFD_CLOEXEC)" {
			f.Operation = TransportOperationOwnedDuplicate
		}
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		f.Errno = uint64(errno)
	}
	return f
}

type TransportDirection struct {
	Bytes                              uint64
	StartedUnixNano, CompletedUnixNano int64
	Error                              TransportError
}

// TransportSnapshot is bounded, passive evidence, never guest Health or
// authority. Transport fields are sampled best effort; HostStartup is its own
// immutable coherent tuple, not a readiness witness.
type TransportSnapshot struct {
	SampledUnixNano                                              int64
	HostStartup                                                  HostStartupSnapshot
	LastConnectFailure                                           TransportConnectFailure
	Version                                                      uint8
	ConnectAttempts                                              uint64
	FirstAttemptUnixNano, LastAttemptUnixNano, ConnectedUnixNano int64
	ConnectError, FDConversion                                   TransportError
	ToGuest, FromGuest                                           TransportDirection
}
type TransportObservation struct {
	Snapshot             TransportSnapshot
	Pending, Unavailable bool
}
type transportDirection struct {
	bytes              atomic.Uint64
	started, completed atomic.Int64
	err                atomic.Uint32
}

func (d *transportDirection) snapshot() TransportDirection {
	return TransportDirection{d.bytes.Load(), d.started.Load(), d.completed.Load(), TransportError(d.err.Load())}
}
func (d *transportDirection) complete(err error) {
	d.err.Store(uint32(transportError(err)))
	d.completed.Store(time.Now().UnixNano())
}

type transportObservation struct {
	lastFailure            atomic.Pointer[TransportConnectFailure]
	attempts               atomic.Uint64
	first, last, connected atomic.Int64
	connectErr, fd         atomic.Uint32
	toGuest, fromGuest     transportDirection
}

func (o *transportObservation) connectAttempt() {
	now := time.Now().UnixNano()
	o.first.CompareAndSwap(0, now)
	o.last.Store(now)
	o.attempts.Add(1)
}
func (o *transportObservation) connectResult(err error) {
	if err != nil {
		// Publish one immutable tuple: concurrent snapshots cannot combine the
		// native domain/code with an unrelated host conversion errno/operation.
		failure := classifyConnectFailure(err)
		failure.UnixNano = time.Now().UnixNano()
		o.lastFailure.Store(&failure)
	}
	o.connectErr.Store(uint32(transportError(err)))
	if err == nil {
		o.connected.Store(time.Now().UnixNano())
	}
}
func (o *transportObservation) fdResult(err error) { o.fd.Store(uint32(transportError(err))) }
func (o *transportObservation) snapshot() TransportSnapshot {
	var failure TransportConnectFailure
	if last := o.lastFailure.Load(); last != nil {
		failure = *last
	}
	return TransportSnapshot{SampledUnixNano: time.Now().UnixNano(), LastConnectFailure: failure, Version: 1, ConnectAttempts: o.attempts.Load(), FirstAttemptUnixNano: o.first.Load(), LastAttemptUnixNano: o.last.Load(), ConnectedUnixNano: o.connected.Load(), ConnectError: TransportError(o.connectErr.Load()), FDConversion: TransportError(o.fd.Load()), ToGuest: o.toGuest.snapshot(), FromGuest: o.fromGuest.snapshot()}
}

// Write observes returned bytes after the original call. It never retains p or
// changes n/error, and a blocked Write cannot block a diagnostic snapshot.
type transportCountingWriter struct {
	dst       io.Writer
	direction *transportDirection
}

func (w transportCountingWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 {
		w.direction.bytes.Add(uint64(n))
	}
	return n, err
}

// At most one fetch may be outstanding, including a blocked rpc.Client.Call
// request write. Neither observation nor cleanup waits for it. A failed/old
// worker stays unavailable; a last valid snapshot survives pending/failure.
type transportPoll struct {
	mu                                    sync.Mutex
	pending, upstreamPending, unavailable bool
	last                                  TransportSnapshot
}

func (p *transportPoll) poll(fetch func() (TransportObservation, error)) TransportObservation {
	p.mu.Lock()
	if !p.pending && !p.unavailable {
		p.pending = true
		go func() {
			result, err := fetch()
			p.mu.Lock()
			defer p.mu.Unlock()
			if err != nil || result.Unavailable || (!result.Pending && result.Snapshot.Version != 1) {
				p.unavailable = true
				p.upstreamPending = false
			} else {
				if result.Snapshot.Version == 1 {
					p.last = result.Snapshot
				}
				p.upstreamPending = result.Pending
			}
			p.pending = false
		}()
	}
	result := TransportObservation{Snapshot: p.last, Pending: p.pending || p.upstreamPending, Unavailable: p.unavailable}
	p.mu.Unlock()
	return result
}
func (p *transportPoll) helper(c *rpc.Client) TransportObservation {
	if c == nil {
		return TransportObservation{Pending: true}
	}
	return p.poll(func() (TransportObservation, error) {
		var s TransportSnapshot
		err := c.Call("Helper.TransportSnapshot", Empty{}, &s)
		return TransportObservation{Snapshot: s}, err
	})
}
