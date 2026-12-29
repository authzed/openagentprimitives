//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// openSerialTransport accepts only the exact device paths checked by
// parseConfig. The image must reserve this console for the guest protocol:
// kernel messages, a getty, or a login shell would corrupt binary frames.
func openSerialTransport(path string) (*os.File, error) {
	switch path {
	case "/dev/ttyS0", "/dev/ttyAMA0", "/dev/hvc0":
	default:
		return nil, errors.New("unsupported guest serial device")
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return serialTransport(fd)
}

// serialTransport takes ownership of fd. A raw, pollable character device is
// required so context cancellation can close blocked guest protocol I/O.
func serialTransport(fd int) (_ *os.File, err error) {
	defer func() {
		if err != nil && fd >= 0 {
			_ = unix.Close(fd)
		}
	}()
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return nil, errors.New("guest serial transport must be a character device")
	}
	termios, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	termios.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	termios.Oflag &^= unix.OPOST
	termios.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	termios.Cflag &^= unix.CSIZE | unix.PARENB
	termios.Cflag |= unix.CS8 | unix.CREAD | unix.CLOCAL
	termios.Cc[unix.VMIN] = 1
	termios.Cc[unix.VTIME] = 0
	if err = unix.IoctlSetTermios(fd, unix.TCSETS, termios); err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "guest-serial-transport")
	if file == nil {
		return nil, errors.New("invalid guest serial descriptor")
	}
	// NewFile owns fd now; it closes on any later error.
	fd = -1
	err = file.SetDeadline(time.Time{})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("guest serial is not pollable: %w", err), file.Close())
	}
	return file, nil
}
