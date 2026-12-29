//go:build unix

package diskimage

import "golang.org/x/sys/unix"

const cloneNoFollow = unix.O_NOFOLLOW
