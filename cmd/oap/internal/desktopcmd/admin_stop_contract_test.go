package desktopcmd

import (
	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/stretchr/testify/require"
	"testing"
)

// Command parsing only; no RunE, socket or Desktop launch.
func TestPrivateAdminStopCommandContract(t *testing.T) {
	root := NewCmd(&apcmd.Globals{})
	cmd, args, err := root.Find([]string{"--support-dir", "/private/tmp/synthetic-owned/support", "execution", "stop"})
	require.NoError(t, err)
	require.Equal(t, "desktop execution stop", cmd.CommandPath())
	require.NoError(t, cmd.ParseFlags(args))
	require.NoError(t, cmd.ValidateArgs(cmd.Flags().Args()))
	support, err := cmd.Flags().GetString("support-dir")
	require.NoError(t, err)
	require.Equal(t, "/private/tmp/synthetic-owned/support", support)
	require.Error(t, cmd.ValidateArgs([]string{"unexpected"}))
}
