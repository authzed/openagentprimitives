//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"fmt"
	"syscall"
	"time"

	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
)

// Process operations are injectable only within this acceptance harness, so
// lifecycle failure tests never have to launch or signal a native VM.
type processOperations struct {
	observe func(int) (native.ProcessIdentity, error)
	signal  func(native.ProcessIdentity, syscall.Signal) error
	absent  func(native.ProcessIdentity) (bool, error)
}
type lifecycleReporter interface {
	Helper()
	Error(...any)
	Errorf(string, ...any)
	Cleanup(func())
}

func (h *nativeHarness) trackDesktop(t lifecycleReporter, binary string, pid int, wait func() error) error {
	// Start has already succeeded. Register ownership cleanup before any fallible
	// observation, executable validation, or report write.
	h.report.DesktopLaunchPID = pid
	h.report.DesktopLaunchedAt = time.Now().UTC().Format(time.RFC3339Nano)
	t.Cleanup(func() { h.shutdown(t) })
	// An unreaped child reserves its PID. Never let Wait release that PID
	// before birth observation finishes; otherwise a replacement could be
	// misattributed as owned. Start waiting on every return/unwind, including
	// failed observation or subsequent validation/persistence failure.
	defer func() { go func() { h.done <- wait() }() }()
	identity, err := h.process.observe(pid)
	if err != nil {
		h.report.Error = fmt.Sprintf("cannot establish owned Desktop birth; retain %s, launched pid %d: %v", h.root, pid, err)
		return fmt.Errorf("%s", h.report.Error)
	}
	h.report.Desktop = identity
	if binary != identity.Executable {
		return fmt.Errorf("Desktop executable mismatch: got %s, want %s", identity.Executable, binary)
	}
	return h.record()
}
