package vmguest

import (
	"errors"
	"io"
	"log/slog"
	"os"

	"golang.org/x/sys/unix"
)

// Cleanup can race cancellation and normal completion. Already-closed resources
// are expected; other cleanup failures must remain observable without hiding
// the operation's primary error.
func closeResource(c io.Closer) {
	if e := c.Close(); e != nil && !errors.Is(e, os.ErrClosed) && !errors.Is(e, io.ErrClosedPipe) {
		slog.Info("guest protocol resource close failed", "error", e)
	}
}
func closeFD(fd int) {
	if e := unix.Close(fd); e != nil {
		slog.Info("guest protocol descriptor close failed", "error", e)
	}
}
