//go:build desktopvm && (!darwin || !arm64 || !cgo)

package desktopvm

import "testing"

type nativeHarness struct{}

func startDesktop(t *testing.T, _ nativeStorageProfile) *nativeHarness {
	t.Helper()
	t.Fatal("native acceptance requires Apple Silicon macOS with cgo")
	return nil
}
func (*nativeHarness) assertPrivateCluster(t *testing.T) {
	t.Helper()
	t.Fatal("unsupported native host")
}

func (*nativeHarness) runInvocationFixture(t *testing.T) { t.Fatal("unsupported native host") }

func (*nativeHarness) runInvocationCases(t *testing.T, _ invocationScenario) {
	t.Helper()
	t.Fatal("unsupported native host")
}
