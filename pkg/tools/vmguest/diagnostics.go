package vmguest

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
)

// ProtocolOperation and ProgressPhase are fixed diagnostics, never wire inputs.
type ProtocolOperation uint8

const (
	ProtocolNone ProtocolOperation = iota
	ProtocolHealth
	ProtocolExec
	ProtocolFile
)

type ProgressPhase uint8

const (
	PhaseIdle ProgressPhase = iota
	PhaseHeader
	PhasePayload
	PhaseFrame
	PhaseComplete
)

type GatePhase uint8

const (
	GateNone GatePhase = iota
	GateDispatch
	GateOutput
	GateFile
)

type FailureClass uint8

const (
	FailureNone FailureClass = iota
	FailureDeadline
	FailureCancelled
	FailureProtocol
	FailureEOF
	FailureClosed
	FailureOther
)

type DirectionProgress struct {
	Phase         ProgressPhase
	Kind          uint8
	Length        uint32
	Frames, Bytes uint64
}

// ProtocolProgress cannot contain command, path, scope, credential or payload.
// Receive and Transmit are independent because stdin and replies are concurrent.
type ProtocolProgress struct {
	Operation                  ProtocolOperation
	Receive, Transmit          DirectionProgress
	Gate                       GatePhase
	GateActive                 bool
	OutputKind                 uint8
	OutputActive, ExitReceived bool
	Terminal, Context          FailureClass
}

type protocolRecorder struct {
	mu       sync.Mutex
	progress ProtocolProgress
}

// ProtocolSnapshot never takes an operation or transport lock and never does IO.
func (c *Client) ProtocolSnapshot() ProtocolProgress {
	c.diagnostics.mu.Lock()
	defer c.diagnostics.mu.Unlock()
	return c.diagnostics.progress
}
func (c *Client) record(update func(*ProtocolProgress)) {
	c.diagnostics.mu.Lock()
	defer c.diagnostics.mu.Unlock()
	update(&c.diagnostics.progress)
}
func (c *Client) startProgress(op ProtocolOperation) {
	c.record(func(p *ProtocolProgress) {
		p.Operation = op
		p.Terminal = FailureNone
		p.Context = FailureNone
		p.ExitReceived = false
	})
}

// ClassifyFailure retains only a bounded error class, never dynamic text.
func ClassifyFailure(err error) FailureClass {
	switch {
	case err == nil:
		return FailureNone
	case errors.Is(err, context.DeadlineExceeded):
		return FailureDeadline
	case errors.Is(err, context.Canceled):
		return FailureCancelled
	case errors.Is(err, ErrProtocol):
		return FailureProtocol
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return FailureEOF
	case errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed), errors.Is(err, os.ErrClosed):
		return FailureClosed
	default:
		return FailureOther
	}
}
func (c *Client) finishProgress(ctx context.Context, err error) {
	c.record(func(p *ProtocolProgress) { p.Terminal = ClassifyFailure(err); p.Context = ClassifyFailure(ctx.Err()) })
}

// Count the actual partial IO too; a blocked IO never holds the recorder lock.
type progressReader struct {
	client *Client
	reader io.Reader
}

func (r progressReader) Read(p []byte) (int, error) {
	n, e := r.reader.Read(p)
	r.client.record(func(s *ProtocolProgress) { s.Receive.Bytes += uint64(n) })
	return n, e
}

type progressWriter struct {
	client *Client
	writer io.Writer
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, e := w.writer.Write(p)
	w.client.record(func(s *ProtocolProgress) { s.Transmit.Bytes += uint64(n) })
	return n, e
}
func (c *Client) receiveHeader() (operation, uint32, error) {
	c.record(func(p *ProtocolProgress) { p.Receive.Phase = PhaseHeader })
	op, n, e := readHeader(progressReader{c, c.conn}, c.limits.MaxFrame)
	if e == nil {
		c.record(func(p *ProtocolProgress) { p.Receive.Kind = uint8(op); p.Receive.Length = n; p.Receive.Frames++ })
	}
	return op, n, e
}
func (c *Client) receivePayload(n uint32) ([]byte, error) {
	c.record(func(p *ProtocolProgress) { p.Receive.Phase = PhasePayload })
	data, e := readPayload(progressReader{c, c.conn}, n)
	if e == nil {
		c.record(func(p *ProtocolProgress) { p.Receive.Phase = PhaseComplete })
	}
	return data, e
}
func (c *Client) transmit(op operation, data []byte) error {
	c.record(func(p *ProtocolProgress) {
		p.Transmit.Phase = PhaseFrame
		p.Transmit.Kind = uint8(op)
		p.Transmit.Length = uint32(len(data))
	})
	e := writeFrame(progressWriter{c, c.conn}, op, data, c.limits.MaxFrame)
	if e == nil {
		c.record(func(p *ProtocolProgress) { p.Transmit.Phase = PhaseComplete; p.Transmit.Frames++ })
	}
	return e
}
func (c *Client) beginDispatch(ctx context.Context) (bool, error) {
	c.record(func(p *ProtocolProgress) { p.Gate = GateDispatch; p.GateActive = true })
	defer c.record(func(p *ProtocolProgress) { p.GateActive = false })
	return c.gates.BeginDispatch(ctx, c.id)
}
func (c *Client) reserveOutput(ctx context.Context, n int64) error {
	c.record(func(p *ProtocolProgress) { p.Gate = GateOutput; p.GateActive = true })
	defer c.record(func(p *ProtocolProgress) { p.GateActive = false })
	return c.gates.ReserveOutput(ctx, n)
}
func (c *Client) drainOutput(w io.Writer, op operation, data []byte) error {
	c.record(func(p *ProtocolProgress) { p.OutputKind = uint8(op); p.OutputActive = true })
	defer c.record(func(p *ProtocolProgress) { p.OutputActive = false })
	_, e := w.Write(data)
	return e
}
