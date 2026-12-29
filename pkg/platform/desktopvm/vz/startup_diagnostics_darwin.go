//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Stages mark entry to startup operations, not readiness or authorization.
// Only a successful Supervisor.Ping establishes readiness.
type startupStage uint8

const (
	startupReadLaunch startupStage = iota + 1
	startupClock
	startupControl
	startupOwnership
	startupBirth
	startupBirthPersist
	startupSupervisor
	startupPower
	startupPowerReady
	startupRPCRegister
	startupRPCServe
)
const startupPrefix = "APVMSTART 1 "
const startupByteLimit = 64 << 10
const startupRecordLimit = 16

type startupRecord struct {
	Stage    startupStage
	UnixNano int64
}
type startupSnapshot struct {
	Records              [startupRecordLimit]startupRecord
	Count, Processed     int
	Dropped, Unavailable bool
}

// The capture stores numbers only: raw stderr is never copied into memory
// retained by the diagnostic. Dropped fragments cannot be joined into a record.
type startupCapture struct {
	mu                                sync.Mutex
	lost                              atomic.Bool
	state                             startupSnapshot
	prefix, field, digits, lineLength int
	number                            int64
	stage                             startupStage
	bad                               bool
}

func (c *startupCapture) reset() {
	c.prefix = 0
	c.field = 0
	c.digits = 0
	c.lineLength = 0
	c.number = 0
	c.stage = 0
	c.bad = false
}
func (c *startupCapture) Write(p []byte) (int, error) {
	if !c.mu.TryLock() {
		c.lost.Store(true)
		return len(p), nil
	}
	defer c.mu.Unlock()
	if c.lost.Swap(false) {
		c.reset()
		c.bad = true
		c.state.Dropped = true
	}
	n := min(len(p), startupByteLimit-c.state.Processed)
	c.state.Processed += n
	if n < len(p) {
		c.state.Dropped = true
	}
	for _, b := range p[:n] {
		c.consume(b)
	}
	return len(p), nil
}
func (c *startupCapture) consume(b byte) {
	c.lineLength++
	if c.lineLength > 64 {
		c.bad = true
	}
	if b == '\n' {
		if !c.bad && c.field == 2 && c.digits > 0 && c.number > 0 {
			if c.state.Count < startupRecordLimit {
				c.state.Records[c.state.Count] = startupRecord{c.stage, c.number}
				c.state.Count++
			} else {
				c.state.Dropped = true
			}
		}
		c.reset()
		return
	}
	if c.bad {
		return
	}
	if c.field == 0 {
		if b != startupPrefix[c.prefix] {
			c.bad = true
			return
		}
		c.prefix++
		if c.prefix == len(startupPrefix) {
			c.field = 1
		}
		return
	}
	if c.field == 1 && b == ' ' && c.digits > 0 {
		if c.number < 1 || c.number > int64(startupRPCServe) {
			c.bad = true
			return
		}
		c.stage = startupStage(c.number)
		c.field = 2
		c.number = 0
		c.digits = 0
		return
	}
	if b < '0' || b > '9' || (c.digits == 0 && b == '0') {
		c.bad = true
		return
	}
	d := int64(b - '0')
	if c.number > (math.MaxInt64-d)/10 {
		c.bad = true
		return
	}
	c.number = c.number*10 + d
	c.digits++
	if (c.field == 1 && c.digits > 2) || (c.field == 2 && c.digits > 19) {
		c.bad = true
	}
}
func (c *startupCapture) snapshot() startupSnapshot {
	if c == nil || !c.mu.TryLock() {
		return startupSnapshot{Unavailable: true}
	}
	defer c.mu.Unlock()
	s := c.state
	s.Dropped = s.Dropped || c.lost.Load()
	return s
}

var startupNames = [...]string{"none", "read-launch", "clock", "control-socket", "ownership-read", "own-birth", "birth-persist", "supervisor-create", "power-register", "power-ready", "rpc-register", "rpc-serve"}

type startupOpenError struct {
	cause   error
	summary string
}

func (e *startupOpenError) Error() string { return e.summary }
func (e *startupOpenError) Unwrap() error { return e.cause }

// pingSupervisor retains the existing deadline and never waits for diagnostic
// drain or process exit. Its callback is the real private Supervisor.Ping RPC.
func pingSupervisor(ctx context.Context, capture *startupCapture, started time.Time, done <-chan struct{}, exitCode *int, ping func(context.Context) error) error {
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pingStart := time.Now()
	err := ping(pingCtx)
	if err == nil {
		return nil
	}
	pingElapsed, elapsed := time.Since(pingStart), time.Since(started)
	known, code := false, 0
	select {
	case <-done:
		// Wait publishes the numeric status before closing done. Never wait
		// for exit just to enrich a startup failure.
		if exitCode != nil {
			known = true
			code = *exitCode
		}
	default:
	}
	s := capture.snapshot()
	phase := "none"
	if s.Count > 0 {
		phase = startupNames[s.Records[s.Count-1].Stage]
	}
	cause := "rpc-failure"
	if errors.Is(err, context.DeadlineExceeded) {
		cause = "deadline"
	} else if errors.Is(err, context.Canceled) {
		cause = "canceled"
	}
	var b strings.Builder
	b.Grow(768)
	fmt.Fprintf(&b, "supervisor startup: phase=%s elapsedNs=%d pingElapsedNs=%d exitKnown=%t exitCode=%d cause=%s dropped=%t unavailable=%t stages=", phase, elapsed.Nanoseconds(), pingElapsed.Nanoseconds(), known, code, cause, s.Dropped, s.Unavailable)
	for i := 0; i < s.Count; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d@%d", s.Records[i].Stage, s.Records[i].UnixNano)
	}
	return &startupOpenError{cause: err, summary: b.String()}
}

type startupEmitter struct {
	fd      int
	enabled bool
}

func newStartupEmitter(role string) startupEmitter {
	if role != "supervisor" {
		return startupEmitter{}
	}
	return startupEmitterForFD(2)
}
func startupEmitterForFD(fd int) startupEmitter {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO || unix.SetNonblock(fd, true) != nil {
		return startupEmitter{}
	}
	return startupEmitter{fd: fd, enabled: true}
}
func (e startupEmitter) mark(stage startupStage) {
	if !e.enabled || stage < startupReadLaunch || stage > startupRPCServe {
		return
	}
	var storage [64]byte
	b := append(storage[:0], startupPrefix...)
	b = strconv.AppendInt(b, int64(stage), 10)
	b = append(b, ' ')
	b = strconv.AppendInt(b, time.Now().UnixNano(), 10)
	b = append(b, '\n')
	// One small atomic pipe write; EAGAIN or any diagnostic failure is dropped.
	_, _ = unix.Write(e.fd, b)
}
