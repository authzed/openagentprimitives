//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"time"
)

func dialHost(ctx context.Context) (io.ReadWriteCloser, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (io.ReadWriteCloser, error) { return nil, errors.Join(err, unix.Close(fd)) }
	err = unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: 5053})
	if err != nil && !errors.Is(err, unix.EINPROGRESS) {
		return fail(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for err != nil {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("vsock connect timed out"))
		}
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		n, e := unix.Poll(p, 50)
		if e != nil && e != unix.EINTR {
			return fail(e)
		}
		if e == unix.EINTR || n == 0 {
			continue
		}
		code, e := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if e != nil {
			return fail(e)
		}
		if code != 0 {
			return fail(unix.Errno(code))
		}
		err = nil
	}
	return os.NewFile(uintptr(fd), "desktop-execution-vsock"), nil
}
