//go:build !darwin

package diskimage

import (
	"errors"
	"os"
	"syscall"
)

func cloneFile(*os.File, string) error { return syscall.ENOTSUP }
func cloneUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.ENOSYS)
}
