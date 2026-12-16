//go:build !unix

package chatgpt

import (
	"context"
	"fmt"
	"os"
	"runtime"
)

// lockFile has no implementation off Unix. Without the cross-process lock two
// refreshes could each spend the same rotating refresh token, so the store
// refuses to operate rather than run unserialized.
func lockFile(context.Context, *os.File) error {
	return fmt.Errorf("chatgpt: credential store is not supported on %s", runtime.GOOS)
}
