package vmguest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"syscall"
)

type outputWriter struct {
	op   operation
	max  uint32
	send func(operation, []byte) error
}

func (w outputWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), int(w.max))
		if e := w.send(w.op, p[:n]); e != nil {
			return total, e
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

// The sole command launcher is guest-side. No host execution fallback exists.
func runCommand(ctx context.Context, root *os.File, c command, input <-chan []byte, output func(operation, []byte) error, max uint32) int32 {
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Dir = root.Name()
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	keys := make([]string, 0, len(c.Env))
	for k := range c.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+c.Env[k])
	}
	// Give exec the actual OS pipe rather than an io.Reader adapter. Its
	// private stdin-copy goroutine otherwise waits forever on an open reader
	// after a child exits without consuming input.
	w, e := cmd.StdinPipe()
	if e != nil {
		return -1
	}
	cmd.Stdout = outputWriter{opStdout, max, output}
	cmd.Stderr = outputWriter{opStderr, max, output}
	done := make(chan struct{})
	defer close(done)
	defer closeResource(w)
	go func() {
		defer closeResource(w)
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case p, ok := <-input:
				if !ok {
					return
				}
				if _, e := w.Write(p); e != nil {
					if !errors.Is(e, io.ErrClosedPipe) && !errors.Is(e, os.ErrClosed) && !errors.Is(e, syscall.EPIPE) {
						slog.Info("guest stdin delivery failed", "error", e)
					}
					return
				}
				// Acknowledge only consumed stdin. At most one chunk is in
				// flight, so backpressure never fills the control-reader queue.
				if e := output(opInputAck, nil); e != nil {
					return
				}
			}
		}
	}()
	// CommandContext kills the command on disconnect; WaitDelay bounds inherited
	// pipes if descendants retain them. Neither is proof of physical VM stop.
	cmd.WaitDelay = guestWaitDelay
	if e := cmd.Run(); e != nil {
		var exit *exec.ExitError
		if errors.As(e, &exit) {
			return int32(exit.ExitCode())
		}
		return -1
	}
	return 0
}
