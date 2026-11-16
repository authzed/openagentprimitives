//go:build mage

package main

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Run the real sampler against systemctl output; no service manager is invoked.
// This catches raw output leaks, missing/ambiguous units and restart flooding.
func TestExecutionStartupSamplerBoundedAndSanitized(t *testing.T) {
	script, err := filepath.Abs("../build/desktop/execution-startup-diagnostics.sh")
	require.NoError(t, err)
	for _, tc := range []struct{ name, body, want string }{
		{"failed unit", "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=exit-code\nExecMainStatus=17\n", "failed failed exit-code 17"},
		{"missing unit", "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nExecMainStatus=0\n", "unknown unknown unknown -1"},
		{"injected output", "LoadState=loaded\nActiveState=SECRET\nSubState=SECRET\nResult=SECRET\nExecMainStatus=999999\n", "unknown unknown unknown -1"},
		{"ambiguous instances", "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\n\nLoadState=loaded\nActiveState=failed\nSubState=failed\nResult=exit-code\nExecMainStatus=9\n", "unknown unknown unknown -1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"systemctl": "#!/bin/sh\nprintf '%s' \"$MOCK_STATE\"\n",
				"timeout":   "#!/bin/sh\nshift 2\nexec \"$@\"\n",
				"sleep":     "#!/bin/sh\nexit 0\n",
				"mkdir":     "#!/bin/sh\nexec /bin/mkdir \"$MOCK_GUARD\"\n",
			} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0700))
			}
			run := func() []byte {
				cmd := exec.Command("sh", script)
				cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "MOCK_STATE="+tc.body, "MOCK_GUARD="+filepath.Join(dir, "guard"))
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				return out
			}
			output := string(run())
			lines := strings.Split(strings.TrimSpace(output), "\n")
			require.Len(t, lines, 42)
			units := 0
			require.LessOrEqual(t, len(output), 8192)
			for _, line := range lines {
				if strings.HasPrefix(line, "APVMPROGRESS ") {
					continue
				}
				units++
				require.Regexp(t, `^APVMUNIT 1 [0-9]+ (docker|import|guest) `, line)
				require.True(t, strings.HasSuffix(line, " "+tc.want), line)
			}
			require.Equal(t, 30, units)
			require.NotContains(t, output, "SECRET")
			require.Empty(t, run(), "same boot restart must emit nothing")
		})
	}
}

// Clock advances only at the existing synthetic sleep boundary. These tests
// catch lost rounds, raw clock leakage, unsafe numeric input and duplicate ends.
func TestExecutionStartupSamplerProgress(t *testing.T) {
	source, err := os.ReadFile("../build/desktop/execution-startup-diagnostics.sh")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, initial, next, sleep, end string
		first, later                    int64
	}{
		{"floor milliseconds", "100.1239 0.0", "101.9876 0.0", "", "complete", 0, 1864},
		{"invalid initial remains unavailable", "SECRET;$(echo INJECTED)", "101.00 0.0", "", "complete", -1, -1},
		{"decreasing clock", "100.00 0.0", "99.99 0.0", "", "complete", 0, -1},
		{"invalid later clock", "100.00 0.0", "1e100 SECRET", "", "complete", 0, -1},
		{"overflow input", "100.00 0.0", "999999999999999999999999.00 0.0", "", "complete", 0, -1},
		{"elapsed out of bound", "100.00 0.0", "220.001 0.0", "", "complete", 0, -1},
		{"inclusive bound", "100.00 0.0", "220.000 0.0", "", "complete", 0, 120000},
		{"terminated", "100.00 0.0", "101.00 0.0", "kill -TERM \"$PPID\"; exit 0", "terminated", 0, 1000},
		{"sleep error", "100.00 0.0", "101.00 0.0", "exit 7", "error", 0, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clock := filepath.Join(dir, "uptime")
			require.NoError(t, os.WriteFile(clock, []byte(tc.initial+"\n"), 0600))
			// No production path or environment override: substitute in a private copy.
			script := filepath.Join(dir, "sampler.sh")
			require.NoError(t, os.WriteFile(script, []byte(strings.ReplaceAll(string(source), "/proc/uptime", clock)), 0700))
			for name, body := range map[string]string{
				"systemctl": "printf 'LoadState=loaded\nActiveState=SECRET\nSubState=dead\nResult=success\nExecMainStatus=0\n'",
				"timeout":   "shift 2; exec \"$@\"",
				"mkdir":     "exec /bin/mkdir \"$MOCK_GUARD\"",
				"sleep":     "printf '%s\n' \"$NEXT_CLOCK\" > \"$CLOCK_FILE\"\n" + tc.sleep,
			} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700))
			}
			run := func() (string, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, "sh", script)
				cmd.Env = append(os.Environ(), "PATH="+dir+":/usr/bin:/bin", "MOCK_GUARD="+filepath.Join(dir, "guard"), "NEXT_CLOCK="+tc.next, "CLOCK_FILE="+clock)
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			output, runErr := run()
			if tc.end == "complete" {
				require.NoError(t, runErr)
			} else {
				require.Error(t, runErr)
			}
			require.NotContains(t, output, "SECRET")
			require.NotContains(t, output, "INJECTED")
			var progress []string
			units := 0
			for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
				if strings.HasPrefix(line, "APVMPROGRESS ") {
					progress = append(progress, line)
				} else {
					require.Regexp(t, `^APVMUNIT 1 [0-9] (docker|import|guest) unknown dead success 0$`, line)
					units++
				}
			}
			require.GreaterOrEqual(t, len(progress), 3)
			require.Equal(t, fmt.Sprintf("APVMPROGRESS 1 start 0 %d running", tc.first), progress[0])
			require.Equal(t, fmt.Sprintf("APVMPROGRESS 1 round 0 %d running", tc.first), progress[1])
			last := strings.Fields(progress[len(progress)-1])
			require.Equal(t, "end", last[2])
			require.Equal(t, tc.end, last[5])
			elapsed, err := strconv.ParseInt(last[4], 10, 64)
			require.NoError(t, err)
			require.Equal(t, tc.later, elapsed)
			if tc.end == "complete" {
				require.Len(t, progress, 12)
				require.Equal(t, 30, units)
				require.Equal(t, "9", last[3])
				for i := 1; i < 10; i++ {
					require.Equal(t, fmt.Sprintf("APVMPROGRESS 1 round %d %d running", i, tc.later), progress[i+1])
				}
			} else {
				require.Len(t, progress, 3)
				require.Equal(t, 3, units)
			}
			again, err := run()
			require.NoError(t, err)
			require.Empty(t, again)
		})
	}
}
