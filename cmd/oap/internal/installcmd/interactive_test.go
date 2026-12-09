package installcmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
)

// TestIsInteractive_AgreesWithApcmdForANullDeviceStdin pins `oap install` and
// `oap init` to the same answer every other command gets from
// apcmd.StdinIsInteractive. The null device is the stream that told them
// apart: it is a character device, so a test for that alone read
// `oap install </dev/null` as somebody at a terminal.
//
// Not parallel: it swaps the process-wide os.Stdin.
func TestIsInteractive_AgreesWithApcmdForANullDeviceStdin(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { _ = devNull.Close() })

	orig := os.Stdin
	os.Stdin = devNull
	t.Cleanup(func() { os.Stdin = orig })

	assert.False(t, isInteractive(), "a null-device stdin is nobody at a terminal")
	assert.Equal(t, apcmd.StdinIsInteractive(os.Stdin), isInteractive(),
		"install/init must agree with apcmd.StdinIsInteractive on the same stream")
}
