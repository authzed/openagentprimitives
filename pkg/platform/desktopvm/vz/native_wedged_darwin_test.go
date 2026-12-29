//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// The absolute deadline is fixed before provisioning; Start retains its 45s
// timeout from the existing Start phase entry. This is an experiment schedule,
// not a production readiness entitlement or a fresh budget after boot.
func nativeWedgedContexts(parent context.Context, absolute time.Time) (context.Context, context.Context, context.CancelFunc) {
	experiment, cancelExperiment := context.WithDeadline(parent, absolute)
	start, cancelStart := context.WithTimeout(experiment, 45*time.Second)
	return start, experiment, func() { cancelStart(); cancelExperiment() }
}

// A failed/expired phase cannot silently proceed to dispatch or fault.
func nativeWedgedPhase(ctx context.Context, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(operation(), ctx.Err())
}

// Only aggregate transport metadata is retained. No frames, payloads, grant
// tokens, or per-call history are captured, even with long-running output.
type nativeWedgedIO struct {
	io.ReadWriteCloser
	mu          sync.Mutex
	read, write nativeWedgedProgress
}
type nativeWedgedProgress struct {
	Begun, Completed, Bytes uint64
	Error                   string
}

func (c *nativeWedgedIO) Read(p []byte) (int, error) {
	c.mu.Lock()
	c.read.Begun++
	c.mu.Unlock()
	n, err := c.ReadWriteCloser.Read(p)
	c.mu.Lock()
	c.read.Completed++
	c.read.Bytes += uint64(n)
	c.read.Error = nativeWedgedIOError(err)
	c.mu.Unlock()
	return n, err
}
func (c *nativeWedgedIO) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.write.Begun++
	c.mu.Unlock()
	n, err := c.ReadWriteCloser.Write(p)
	c.mu.Lock()
	c.write.Completed++
	c.write.Bytes += uint64(n)
	c.write.Error = nativeWedgedIOError(err)
	c.mu.Unlock()
	return n, err
}
func (c *nativeWedgedIO) progress() (nativeWedgedProgress, nativeWedgedProgress) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.read, c.write
}
func nativeWedgedIOError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, io.EOF):
		return "EOF"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	default:
		return "transport error (text omitted)"
	}
}

func nativeWedgedError(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if len(text) > 512 {
		return text[:509] + "..."
	}
	return text
}
