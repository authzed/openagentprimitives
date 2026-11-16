//go:build darwin && arm64 && cgo

package vz

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
)

// Drain beyond 64KiB without further disk writes. A blocked diagnostics disk can
// stall this pipe, but independent physical termination never uses this queue.
func boundedConsole(dir string) (*os.File, *os.File, error) {
	r, w, e := os.Pipe()
	if e != nil {
		return nil, nil, e
	}
	f, e := os.OpenFile(filepath.Join(dir, "console.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		closeLogged(r)
		closeLogged(w)
		return nil, nil, e
	}
	go func() {
		_, e := io.CopyN(f, r, 64<<10)
		if e != nil && !errors.Is(e, io.EOF) {
			slog.Info("bounded console capture ended", "error", e)
		}
		closeLogged(f)
		if _, e = io.Copy(io.Discard, r); e != nil && !errors.Is(e, os.ErrClosed) {
			slog.Info("console drain ended", "error", e)
		}
	}()
	return r, w, nil
}
