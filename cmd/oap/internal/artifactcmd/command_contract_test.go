package artifactcmd

import (
	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/stretchr/testify/require"
	"testing"
)

// Args validation alone: never RunE, Bundle, Secret reads or a port-forward.
func TestRawStoreGetCommandContract(t *testing.T) {
	root := NewCmd(&apcmd.Globals{})
	cmd, args, err := root.Find([]string{"store", "get", "file://synthetic-fixture"})
	require.NoError(t, err)
	require.Equal(t, "artifact store get", cmd.CommandPath())
	require.NoError(t, cmd.ValidateArgs(args))
	versioned, args, err := root.Find([]string{"get", "file://synthetic-fixture"})
	require.NoError(t, err)
	require.ErrorContains(t, versioned.ValidateArgs(args), "accepts 2 arg(s), received 1")
}
