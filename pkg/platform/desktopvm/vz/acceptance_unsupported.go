//go:build desktopvm && (!darwin || !arm64 || !cgo)

package vz

import "fmt"

func AcceptanceSupported() error {
	return fmt.Errorf("native acceptance requires Apple Silicon macOS with cgo")
}
