package vz

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/rpc"
	"os"
)

func closeLogged(c io.Closer) {
	if err := c.Close(); err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, rpc.ErrShutdown) {
		slog.Info("desktop VM close failed", "error", err)
	}
}
