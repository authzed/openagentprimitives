package vmguest

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// openRoot rejects symlinks in configured root components as well as requests.
func openRoot(path string) (*os.File, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, ErrProtocol
	}
	fd, e := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	for _, s := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if s == "" {
			continue
		}
		if s == "." || s == ".." {
			closeFD(fd)
			return nil, ErrProtocol
		}
		next, e := unix.Openat(fd, s, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		closeFD(fd)
		if e != nil {
			return nil, e
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), path), nil
}

// Every component is resolved relative to an owned directory fd. O_NONBLOCK
// prevents a malicious FIFO from blocking before fstat rejects nonregular files.
func openRegular(root *os.File, path string, put bool) (*os.File, error) {
	if e := validPath(path); e != nil {
		return nil, e
	}
	fd, e := unix.FcntlInt(root.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	defer func() { closeFD(fd) }()
	parts := strings.Split(path, "/")
	for _, s := range parts[:len(parts)-1] {
		created := false
		if put {
			e := unix.Mkdirat(fd, s, 0755)
			if e != nil && !errors.Is(e, unix.EEXIST) {
				return nil, e
			}
			created = e == nil
		}
		next, e := unix.Openat(fd, s, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if e != nil {
			return nil, e
		}
		closeFD(fd)
		fd = next
		if created {
			if e := unix.Fchmod(fd, 0755); e != nil {
				return nil, e
			}
		}
	}
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	if put {
		flags = unix.O_WRONLY | unix.O_CREAT | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	}
	out, e := unix.Openat(fd, parts[len(parts)-1], flags, 0644)
	if e != nil {
		return nil, e
	}
	f := os.NewFile(uintptr(out), path)
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		closeResource(f)
		return nil, ErrProtocol
	}
	if put {
		if e = f.Chmod(0644); e == nil {
			e = f.Truncate(0)
		}
		if e != nil {
			closeResource(f)
			return nil, e
		}
	}
	return f, nil
}
func sizeBytes(n int64) []byte {
	var p [8]byte
	binary.BigEndian.PutUint64(p[:], uint64(n))
	return p[:]
}
func parseSize(p []byte) (int64, error) {
	if len(p) != 8 {
		return 0, ErrProtocol
	}
	n := int64(binary.BigEndian.Uint64(p))
	if n < 0 {
		return 0, ErrProtocol
	}
	return n, nil
}
func copyFileFrames(r io.Reader, n int64, max uint32, send func(operation, []byte) error) error {
	buf := make([]byte, min(int64(max), n))
	for n > 0 {
		want := min(int64(len(buf)), n)
		if _, e := io.ReadFull(r, buf[:want]); e != nil {
			return e
		}
		if e := send(opFileData, buf[:want]); e != nil {
			return e
		}
		n -= want
	}
	return send(opFileEnd, nil)
}
