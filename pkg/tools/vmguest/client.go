package vmguest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
)

const guestWaitDelay = time.Second

// Client owns a single already-bound duplex connection, with no reconnect or
// replay. Close must unblock all concurrent Read/Write calls; the transport
// must support one concurrent reader and writer. The caller owns physical
// lease supervision independently of this connection. dispatchID must be recovered from durable attempt identity, never
// regenerated when binding a new connection. One operation runs at a time.
type Client struct {
	diagnostics                   protocolRecorder
	conn                          io.ReadWriteCloser
	id                            string
	limits                        Limits
	gates                         HostGates
	sem                           chan struct{}
	writeMu                       sync.Mutex
	mu                            sync.Mutex
	dispatched                    bool
	intent                        []byte
	known                         bool
	result                        toolsexec.Result
	outcome                       error
	fileBytes, files, outputBytes int64 // protected by serialized operation ownership
}

var _ toolsexec.Executor = (*Client)(nil)
var _ toolsexec.StreamingExecutor = (*Client)(nil)

func NewClient(conn io.ReadWriteCloser, dispatchID string, limits Limits, gates HostGates) (*Client, error) {
	if conn == nil || !idPattern.MatchString(dispatchID) {
		return nil, ErrProtocol
	}
	if e := limits.validate(); e != nil {
		return nil, e
	}
	if e := gates.validate(); e != nil {
		return nil, e
	}
	return &Client{conn: conn, id: dispatchID, limits: limits, gates: gates, sem: make(chan struct{}, 1)}, nil
}
func (c *Client) Close() error { return c.conn.Close() }
func (c *Client) acquire(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		if e := ctx.Err(); e != nil {
			<-c.sem
			return e
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *Client) release() { <-c.sem }
func (c *Client) send(op operation, p []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.transmit(op, p)
}
func (c *Client) readExpected(want operation) ([]byte, error) {
	op, n, e := c.receiveHeader()
	if e != nil {
		return nil, e
	}
	if op != want {
		return nil, ErrProtocol
	}
	if (want == opOK && n != 0) || (want == opFileSize && n != 8) {
		return nil, ErrProtocol
	}
	return c.receivePayload(n)
}
func (c *Client) operation(ctx context.Context, fn func() error) error {
	if e := c.acquire(ctx); e != nil {
		return e
	}
	defer c.release()
	stop := watchCancellation(ctx, func() { closeResource(c.conn) })
	defer stop()
	e := fn()
	if e != nil {
		closeResource(c.conn)
		if ctx.Err() != nil {
			c.finishProgress(ctx, ctx.Err())
			return ctx.Err()
		}
	}
	c.finishProgress(ctx, e)
	return e
}
func (c *Client) Health(ctx context.Context) error {
	return c.operation(ctx, func() error {
		c.startProgress(ProtocolHealth)
		if e := c.send(opHealth, nil); e != nil {
			return e
		}
		_, e := c.readExpected(opOK)
		return e
	})
}
func (c *Client) reserveFile(ctx context.Context, n int64) error {
	if n < 0 || n > c.limits.MaxFileBytes-c.fileBytes || c.files >= c.limits.MaxFiles {
		return ErrProtocol
	}
	if e := c.gates.ReserveFile(ctx, n); e != nil {
		return e
	}
	c.files++
	c.fileBytes += n
	return nil
}

// MaxBufferedFileBytes reports the limit staging must apply BEFORE reading an
// input into []byte. A sandbox adapter forwards it through FileTransferLimits.
func (c *Client) MaxBufferedFileBytes() int64 { return min(MaxBufferedFileSize, c.limits.MaxFileBytes) }

// PutFile and GetFile are bound operations for a sandbox FileTransferer adapter.
// Paths name guest-relative regular files; they never name host files.
func (c *Client) PutFile(ctx context.Context, path string, data []byte) error {
	if int64(len(data)) > c.MaxBufferedFileBytes() {
		return ErrFileTooLarge
	}
	if e := validPath(path); e != nil {
		return e
	}
	return c.operation(ctx, func() error {
		if e := c.reserveFile(ctx, int64(len(data))); e != nil {
			return e
		}
		p, e := json.Marshal(struct {
			Path string
			Size int64
		}{path, int64(len(data))})
		if e != nil {
			return e
		}
		if e := c.send(opPut, p); e != nil {
			return e
		}
		if e := copyFileFrames(bytes.NewReader(data), int64(len(data)), c.limits.MaxFrame, c.send); e != nil {
			return e
		}
		_, e = c.readExpected(opOK)
		return e
	})
}
func (c *Client) GetFile(ctx context.Context, path string) (data []byte, err error) {
	if e := validPath(path); e != nil {
		return nil, e
	}
	err = c.operation(ctx, func() error {
		p, e := json.Marshal(struct{ Path string }{path})
		if e != nil {
			return e
		}
		if e := c.send(opGet, p); e != nil {
			return e
		}
		p, e = c.readExpected(opFileSize)
		if e != nil {
			return e
		}
		size, e := parseSize(p)
		if e != nil {
			return e
		}
		if size > c.MaxBufferedFileBytes() {
			return ErrFileTooLarge
		}
		if e = c.reserveFile(ctx, size); e != nil {
			return e
		}
		// The declared size is now both reserved and hard-capped. Allocate
		// once to avoid bytes.Buffer growth doubling the buffered working set.
		b := bytes.NewBuffer(make([]byte, 0, int(size)))
		if e = receiveFile(c.conn, b, size, c.limits.MaxFrame); e != nil {
			return e
		}
		data = b.Bytes()
		return nil
	})
	return
}
func (c *Client) Exec(ctx context.Context, req toolsexec.Request) (toolsexec.Result, error) {
	// Exec has finite stdin even when the request omitted it.
	if req.Stdin == nil {
		req.Stdin = bytes.NewReader(nil)
	}
	s, e := c.StreamExec(ctx, req)
	if e != nil {
		return toolsexec.Result{ExitCode: -1}, e
	}
	defer s.Close()
	var wg sync.WaitGroup
	// Drain errors are reported by Wait: read-loop writes fail when these pipes
	// close, and transport errors close both pipes with that same error.
	wg.Go(func() { _, _ = io.Copy(io.Discard, s.Stdout) })
	wg.Go(func() { _, _ = io.Copy(io.Discard, s.Stderr) })
	_, e = s.Wait()
	wg.Wait()
	c.mu.Lock()
	r := cloneResult(c.result)
	c.mu.Unlock()
	return r, e
}
func cloneResult(r toolsexec.Result) toolsexec.Result {
	r.Stdout = bytes.Clone(r.Stdout)
	r.Stderr = bytes.Clone(r.Stderr)
	return r
}
func capture(dst *[]byte, truncated *bool, p []byte) {
	n := min(len(p), toolsexec.MaxStreamBytes-len(*dst))
	*dst = append(*dst, p[:n]...)
	if n < len(p) {
		*truncated = true
	}
}
func (c *Client) StreamExec(ctx context.Context, req toolsexec.Request) (*toolsexec.Stream, error) {
	cmd := command{c.id, req.Command, req.Env}
	if e := cmd.validate(); e != nil {
		return nil, e
	}
	p, e := json.Marshal(cmd)
	if e != nil {
		return nil, e
	}
	if uint64(len(p)) > uint64(c.limits.MaxFrame) || int64(len(p)) > c.limits.MaxInputBytes {
		return nil, ErrProtocol
	}
	if e = c.acquire(ctx); e != nil {
		return nil, e
	}
	c.mu.Lock()
	if c.dispatched {
		same := bytes.Equal(p, c.intent)
		known := c.known
		r := cloneResult(c.result)
		outcome := c.outcome
		c.mu.Unlock()
		c.release()
		if !same {
			return nil, ErrProtocol
		}
		if !known {
			return nil, ErrIndeterminate
		}
		exitResult := r
		exitResult.Stdout = nil
		exitResult.Stderr = nil
		return &toolsexec.Stream{Stdin: closedWriter{}, Stdout: io.NopCloser(bytes.NewReader(r.Stdout)), Stderr: io.NopCloser(bytes.NewReader(r.Stderr)), Wait: func() (toolsexec.Result, error) { return exitResult, outcome }, Close: func() error { return nil }}, nil
	}
	c.dispatched = true
	c.intent = bytes.Clone(p)
	c.mu.Unlock()
	c.startProgress(ProtocolExec)
	permitted, e := c.beginDispatch(ctx)
	if e != nil || !permitted {
		if e != nil {
			c.finishProgress(ctx, e)
		} else {
			c.finishProgress(ctx, ErrIndeterminate)
		}
		c.release()
		if e != nil {
			return nil, e
		}
		return nil, ErrIndeterminate
	}
	// Cancellation is connection teardown, independent of the shared write lock,
	// output consumers, and stdin source. No cancellation frame can queue behind data.
	done := make(chan struct{})
	retired := make(chan struct{})
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	abort := func() {
		closeResource(c.conn)
		// io.Pipe.CloseWithError always returns nil.
		_ = outW.CloseWithError(context.Canceled)
		_ = errW.CloseWithError(context.Canceled)
	}
	stop := watchCancellation(ctx, abort)
	if e = c.send(opExec, p); e != nil {
		c.finishProgress(ctx, e)
		stop()
		abort()
		c.release()
		return nil, e
	}
	stdin := &inputWriter{c: c, done: retired, ctx: ctx, bytes: int64(len(p)), ack: make(chan struct{}, 1)}
	var waitResult toolsexec.Result
	var waitErr error
	pumpErr := make(chan error, 1)
	go func() {
		r := toolsexec.Result{ExitCode: -1}
		e := func() error {
			for {
				op, n, e := c.receiveHeader()
				if e != nil {
					return e
				}
				switch op {
				case opInputAck:
					if n != 0 || !stdin.pending.CompareAndSwap(true, false) {
						return ErrProtocol
					}
					select {
					case stdin.ack <- struct{}{}:
					default:
						return ErrProtocol
					}
				case opStdout, opStderr:
					if n == 0 || int64(n) > c.limits.MaxOutputBytes-c.outputBytes {
						return ErrProtocol
					}
					if e = c.reserveOutput(ctx, int64(n)); e != nil {
						return e
					}
					c.outputBytes += int64(n)
					p, e := c.receivePayload(n)
					if e != nil {
						return e
					}
					if op == opStdout {
						capture(&r.Stdout, &r.StdoutTruncated, p)
						e = c.drainOutput(outW, opStdout, p)
					} else {
						capture(&r.Stderr, &r.StderrTruncated, p)
						e = c.drainOutput(errW, opStderr, p)
					}
					if e != nil {
						return e
					}
				case opExit:
					if n == 0 || n > 16 {
						return ErrProtocol
					}
					p, e := c.receivePayload(n)
					if e != nil {
						return e
					}
					code, e := strconv.ParseInt(string(p), 10, 32)
					if e != nil || strconv.FormatInt(code, 10) != string(p) || code < -1 || code > 255 {
						return ErrProtocol
					}
					if code == -1 {
						return errors.New("guest command failed to report an exit status")
					}
					c.record(func(p *ProtocolProgress) { p.ExitReceived = true })
					r.ExitCode = int32(code)
					return nil
				default:
					return ErrProtocol
				}
			}
		}()
		// Retire writers atomically with their final error callback before
		// publishing completion or making the connection available to harvest.
		c.writeMu.Lock()
		close(retired)
		c.writeMu.Unlock()
		stop()
		if ctx.Err() != nil {
			abort()
			if e == nil {
				e = ctx.Err()
			}
		}
		select {
		case inputErr := <-pumpErr:
			e = inputErr
		default:
		}
		if e != nil {
			abort()
			r.ExitCode = -1
		}
		_ = outW.CloseWithError(e)
		_ = errW.CloseWithError(e)
		c.mu.Lock()
		c.result = r
		c.outcome = e
		c.known = e == nil
		c.mu.Unlock()
		waitResult = r
		waitResult.Stdout = nil
		waitResult.Stderr = nil
		waitErr = e
		c.finishProgress(ctx, e)
		close(done)
		c.release()
	}()
	var exposedStdin io.WriteCloser = stdin
	if req.Stdin != nil {
		exposedStdin = closedWriter{}
		go func() {
			_, e := io.Copy(stdin, req.Stdin)
			if e == nil {
				e = stdin.Close()
			}
			if e != nil && !errors.Is(e, os.ErrClosed) {
				c.writeMu.Lock()
				defer c.writeMu.Unlock()
				select {
				case <-retired:
					return
				default:
				}
				pumpErr <- e
				abort()
			}
		}()
	}
	return &toolsexec.Stream{Stdin: exposedStdin, Stdout: outR, Stderr: errR, Wait: func() (toolsexec.Result, error) { <-done; return waitResult, waitErr }, Close: func() error {
		select {
		case <-done:
		default:
			abort()
		}
		closeResource(outR)
		closeResource(errR)
		return nil
	}}, nil
}

type closedWriter struct{}

func (closedWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }
func (closedWriter) Close() error              { return nil }

type inputWriter struct {
	c       *Client
	done    <-chan struct{}
	ctx     context.Context
	mu      sync.Mutex
	closed  bool
	bytes   int64
	ack     chan struct{}
	pending atomic.Bool
}

func (w *inputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	total := 0
	for len(p) > 0 {
		n := min(len(p), int(w.c.limits.MaxFrame))
		w.c.writeMu.Lock()
		select {
		case <-w.done:
			w.c.writeMu.Unlock()
			return total, os.ErrClosed
		default:
		}
		// Every transport-affecting action belongs to this operation until
		// retirement, including budget denial and write-error teardown.
		if int64(n) > w.c.limits.MaxInputBytes-w.bytes {
			closeResource(w.c.conn)
			w.c.writeMu.Unlock()
			return total, ErrProtocol
		}
		w.pending.Store(true)
		e := w.c.transmit(opStdin, p[:n])
		if e != nil {
			closeResource(w.c.conn)
		}
		w.c.writeMu.Unlock()
		if e != nil {
			return total, e
		}
		select {
		case <-w.ack:
		case <-w.done:
			return total, os.ErrClosed
		case <-w.ctx.Done():
			return total, w.ctx.Err()
		}
		w.bytes += int64(n)
		total += n
		p = p[n:]
	}
	return total, nil
}
func (w *inputWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	w.c.writeMu.Lock()
	defer w.c.writeMu.Unlock()
	select {
	case <-w.done:
		return nil
	default:
	}
	return w.c.transmit(opStdinEOF, nil)
}

// Retiring a cancellation callback waits for an already-started close, so a
// completed operation cannot close a later operation's shared transport.
func watchCancellation(ctx context.Context, abort func()) func() {
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(finished); abort() })
	return func() {
		if !stop() {
			<-finished
		}
	}
}
