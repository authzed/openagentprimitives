// apvmguest is a Linux guest-only agent. Its trusted launcher supplies an
// connected stream socket at fd 3; native vsock wiring is separate.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	"golang.org/x/sys/unix"
)

// inheritedTransport takes ownership on success. Set nonblocking before NewFile
// so the Go poller can interrupt blocked I/O on Close. No sockaddr conversion
// occurs: unlike net.FileConn, this supports a supplied Linux AF_VSOCK stream.
func inheritedTransport(fd int) (*os.File, error) {
	kind, e := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if e != nil {
		return nil, e
	}
	if kind != unix.SOCK_STREAM {
		return nil, errors.New("guest transport must be a connected stream socket")
	}
	if e = unix.SetNonblock(fd, true); e != nil {
		return nil, e
	}
	unix.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "guest-transport")
	if f == nil {
		return nil, errors.New("invalid guest transport descriptor")
	}
	if e = f.SetDeadline(time.Time{}); e != nil {
		return nil, errors.Join(fmt.Errorf("guest transport is not pollable: %w", e), f.Close())
	}
	return f, nil
}
func run(ctx context.Context, args []string, conn io.ReadWriteCloser) error {
	fs := flag.NewFlagSet("apvmguest", flag.ContinueOnError)
	var l vmguest.Limits
	var frame uint
	fs.StringVar(&l.Root, "root", "", "trusted absolute guest workspace root (no symlinks)")
	fs.UintVar(&frame, "max-frame", 0, "maximum frame bytes (256 to 1048576)")
	fs.Int64Var(&l.MaxInputBytes, "max-input-bytes", 0, "aggregate command and stdin bytes")
	fs.Int64Var(&l.MaxOutputBytes, "max-output-bytes", 0, "aggregate stdout and stderr bytes")
	fs.Int64Var(&l.MaxFileBytes, "max-file-bytes", 0, "aggregate bytes across both file directions")
	fs.Int64Var(&l.MaxFiles, "max-files", 0, "aggregate file transfer count")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if fs.NArg() != 0 || frame > vmguest.MaxFrame {
		return errors.New("invalid guest arguments")
	}
	l.MaxFrame = uint32(frame)
	return vmguest.Serve(ctx, conn, l)
}
func main() {
	if runtime.GOOS != "linux" {
		fmt.Fprintln(os.Stderr, "apvmguest requires a Linux execution guest")
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	conn, e := inheritedTransport(3)
	if e != nil {
		fmt.Fprintln(os.Stderr, "apvmguest transport:", e)
		os.Exit(1)
	}
	if e := run(ctx, os.Args[1:], conn); e != nil {
		fmt.Fprintln(os.Stderr, "apvmguest:", e)
		os.Exit(1)
	}
}
