//go:build darwin

package diskimage

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func cloneFile(source *os.File, destination string) error {
	// Do not opt into ACL copying; the clone must not inherit source ownership.
	err := unix.Fclonefileat(int(source.Fd()), unix.AT_FDCWD, destination, unix.CLONE_NOOWNERCOPY)
	runtime.KeepAlive(source)
	return err
}

func cloneUnsupported(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOSYS)
}
