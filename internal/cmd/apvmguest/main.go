// apvmguest is a Linux guest-only agent. Its trusted launcher supplies a
// connected stream socket at fd 3 by default. A reviewed image may instead
// bind it to a dedicated serial console without adding a guest network device.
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
func parseConfig(args []string) (vmguest.Limits, string, error) {
	fs := flag.NewFlagSet("apvmguest", flag.ContinueOnError)
	var l vmguest.Limits
	var frame uint
	var serial string
	fs.StringVar(&serial, "serial-device", "", "trusted guest serial console device")
	fs.StringVar(&l.Root, "root", "", "trusted absolute guest workspace root (no symlinks)")
	fs.UintVar(&frame, "max-frame", 0, "maximum frame bytes (256 to 1048576)")
	fs.Int64Var(&l.MaxInputBytes, "max-input-bytes", 0, "aggregate command and stdin bytes")
	fs.Int64Var(&l.MaxOutputBytes, "max-output-bytes", 0, "aggregate stdout and stderr bytes")
	fs.Int64Var(&l.MaxFileBytes, "max-file-bytes", 0, "aggregate bytes across both file directions")
	fs.Int64Var(&l.MaxFiles, "max-files", 0, "aggregate file transfer count")
	if e := fs.Parse(args); e != nil {
		return l, "", e
	}
	if fs.NArg() != 0 || frame > vmguest.MaxFrame {
		return l, "", errors.New("invalid guest arguments")
	}
	switch serial {
	case "", "/dev/ttyS0", "/dev/ttyAMA0", "/dev/hvc0":
	default:
		return l, "", errors.New("unsupported guest serial device")
	}
	l.MaxFrame = uint32(frame)
	return l, serial, nil
}
func run(ctx context.Context, args []string, conn io.ReadWriteCloser) error {
	l, _, e := parseConfig(args)
	if e != nil {
		return e
	}
	return vmguest.Serve(ctx, conn, l)
}
func main() {
	if runtime.GOOS != "linux" {
		fmt.Fprintln(os.Stderr, "apvmguest requires a Linux execution guest")
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	limits, serial, e := parseConfig(os.Args[1:])
	if e != nil {
		fmt.Fprintln(os.Stderr, "apvmguest configuration:", e)
		os.Exit(1)
	}
	var conn *os.File
	if serial == "" {
		conn, e = inheritedTransport(3)
	} else {
		conn, e = openSerialTransport(serial)
	}
	if e != nil {
		fmt.Fprintln(os.Stderr, "apvmguest transport:", e)
		os.Exit(1)
	}
	if e := vmguest.Serve(ctx, conn, limits); e != nil {
		fmt.Fprintln(os.Stderr, "apvmguest:", e)
		os.Exit(1)
	}
}
