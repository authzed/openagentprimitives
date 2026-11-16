package vmguest

import (
	"context"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
)

// Serve runs ONLY inside the guest. Closing conn cancels execution without
// waiting for output or stdin consumers. Host physical supervision is separate.
func Serve(parent context.Context, conn io.ReadWriteCloser, limits Limits) error {
	defer closeResource(conn)
	if e := limits.validate(); e != nil {
		return e
	}
	root, e := openRoot(limits.Root)
	if e != nil {
		return e
	}
	defer closeResource(root)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { closeResource(conn) })
	defer stop()
	var active atomic.Bool
	var writeMu sync.Mutex
	send := func(op operation, p []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if op == opInputAck && !active.Load() {
			return nil
		}
		return writeFrame(conn, op, p, limits.MaxFrame)
	}
	dispatched := false
	var input chan []byte
	var stdinClosed bool
	var inputBytes, outputBytes, fileBytes, files int64
	var outputMu sync.Mutex
	output := func(op operation, p []byte) error {
		outputMu.Lock()
		if int64(len(p)) > limits.MaxOutputBytes-outputBytes {
			outputMu.Unlock()
			cancel()
			return ErrProtocol
		}
		outputBytes += int64(len(p))
		outputMu.Unlock()
		if e := send(op, p); e != nil {
			cancel()
			return e
		}
		return nil
	}
	reserve := func(n int64) error {
		if n < 0 || n > limits.MaxFileBytes-fileBytes || files >= limits.MaxFiles {
			return ErrProtocol
		}
		files++
		fileBytes += n
		return nil
	}
	for {
		op, n, e := readHeader(conn, limits.MaxFrame)
		if e != nil {
			return e
		}
		switch op {
		case opStdin:
			if !dispatched || stdinClosed || n == 0 || int64(n) > limits.MaxInputBytes-inputBytes {
				return ErrProtocol
			}
			inputBytes += int64(n)
		case opStdinEOF:
			if !dispatched || stdinClosed || n != 0 {
				return ErrProtocol
			}
		case opExec:
			if dispatched || active.Load() || int64(n) > limits.MaxInputBytes {
				return ErrProtocol
			}
		case opPut, opGet, opHealth:
			if active.Load() {
				return ErrProtocol
			}
		case opCancel:
			if !active.Load() || n != 0 {
				return ErrProtocol
			}
			cancel()
			return context.Canceled
		default:
			return ErrProtocol
		}
		p, e := readPayload(conn, n)
		if e != nil {
			return e
		}
		switch op {
		case opHealth:
			if n != 0 {
				return ErrProtocol
			}
			if e = send(opOK, nil); e != nil {
				return e
			}
		case opExec:
			var cmd command
			if e = decode(p, &cmd); e != nil {
				return e
			}
			if e = cmd.validate(); e != nil {
				return e
			}
			dispatched = true
			inputBytes = int64(n)
			active.Store(true)
			input = make(chan []byte, 2)
			go func() {
				code := runCommand(ctx, root, cmd, input, output, limits.MaxFrame)
				active.Store(false)
				p := []byte(strconv.FormatInt(int64(code), 10))
				if e := send(opExit, p); e != nil {
					cancel()
				}
			}()
		case opStdin:
			if !active.Load() {
				continue
			} // Retire bytes already in flight at exit.
			// Never queue unbounded stdin or block the control reader on a guest process.
			select {
			case input <- p:
			case <-ctx.Done():
				return ctx.Err()
			default:
				return ErrProtocol
			}
		case opStdinEOF:
			stdinClosed = true
			close(input)
		case opPut:
			var req struct {
				Path string
				Size int64
			}
			if e = decode(p, &req); e != nil {
				return e
			}
			if e = reserve(req.Size); e != nil {
				return e
			}
			f, e := openRegular(root, req.Path, true)
			if e != nil {
				return e
			}
			e = receiveFile(conn, f, req.Size, limits.MaxFrame)
			closeErr := f.Close()
			if e != nil {
				return e
			}
			if closeErr != nil {
				return closeErr
			}
			if e = send(opOK, nil); e != nil {
				return e
			}
		case opGet:
			var req struct{ Path string }
			if e = decode(p, &req); e != nil {
				return e
			}
			f, e := openRegular(root, req.Path, false)
			if e != nil {
				return e
			}
			st, e := f.Stat()
			if e != nil {
				closeResource(f)
				return e
			}
			if e = reserve(st.Size()); e != nil {
				closeResource(f)
				return e
			}
			if e = send(opFileSize, sizeBytes(st.Size())); e == nil {
				e = copyFileFrames(f, st.Size(), limits.MaxFrame, send)
			}
			closeErr := f.Close()
			if e != nil {
				return e
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
}
func receiveFile(r io.Reader, w io.Writer, remaining int64, max uint32) error {
	for {
		op, n, e := readHeader(r, max)
		if e != nil {
			return e
		}
		if op == opFileEnd {
			if n != 0 || remaining != 0 {
				return ErrProtocol
			}
			return nil
		}
		if op != opFileData || n == 0 || int64(n) > remaining {
			return ErrProtocol
		}
		p, e := readPayload(r, n)
		if e != nil {
			return e
		}
		if e = writeAll(w, p); e != nil {
			return e
		}
		remaining -= int64(n)
	}
}
