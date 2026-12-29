//go:build desktopvm

package desktopvm

import (
	"testing"
)

func TestNativeDesktopStartup(t *testing.T) {
	h := startDesktop(t, nativeStorageControlOnly)
	h.assertPrivateCluster(t)
}

func TestNativeDesktopToolCalls(t *testing.T) {
	h := startDesktop(t, nativeStorageCombined)
	h.assertPrivateCluster(t)
	h.runInvocationFixture(t)
}

// One actual native invocation; structural evidence is not an active canary test.
func TestNativeDesktopOfflineKind(t *testing.T) {
	h := startDesktop(t, nativeStorageCombined)
	h.assertPrivateCluster(t)
	h.runInvocationCases(t, invocationOfflineKind)
}

func TestNativeDesktopAdminStop(t *testing.T) {
	h := startDesktop(t, nativeStorageCombined)
	h.assertPrivateCluster(t)
	h.runInvocationCases(t, invocationAdminStop)
}
