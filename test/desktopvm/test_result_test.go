//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHarnessResultProbe(t *testing.T) {
	mode := os.Getenv("OAP_ACCEPTANCE_RESULT_PROBE")
	if mode == "" {
		t.Skip("subprocess fixture only")
	}
	t.Cleanup(func() { fmt.Println("cleanup-finished") })
	fmt.Println("Authorization: Bearer private-probe-value")
	fmt.Println("https://owned.invalid/output?signature=private-signed-value")
	if mode == "fail" {
		t.Error("synthetic assertion failed before successful cleanup")
	}
}

func TestHarnessPersistsOverallExitAfterCleanup(t *testing.T) {
	binary, err := os.Executable()
	require.NoError(t, err)
	for _, mode := range []string{"pass", "fail"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0700))
			cmd := exec.Command(binary, "-test.run=^TestHarnessResultProbe$", "-test.v")
			cmd.Env = append(os.Environ(), "OAP_ACCEPTANCE_TEST_REPORT="+dir, "OAP_ACCEPTANCE_RESULT_PROBE="+mode)
			err := cmd.Run()
			if mode == "fail" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			b, err := os.ReadFile(filepath.Join(dir, "test-result.json"))
			require.NoError(t, err)
			var result struct {
				ExitCode        int
				CleanupFinished bool
			}
			require.NoError(t, json.Unmarshal(b, &result))
			if mode == "fail" {
				require.Equal(t, 1, result.ExitCode)
			} else {
				require.Zero(t, result.ExitCode)
			}
			require.True(t, result.CleanupFinished)
			log, err := os.ReadFile(filepath.Join(dir, "test-output.log"))
			require.NoError(t, err)
			require.Contains(t, string(log), "cleanup-finished")
			require.NotContains(t, string(log), "private-probe-value")
			require.NotContains(t, string(log), "private-signed-value")
		})
	}
}
