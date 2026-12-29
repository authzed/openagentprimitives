//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"io"
	"os/exec"
	"strings"
	"testing"
)

func TestInvocationArtifactReadUsesPrivateRawStoreCommand(t *testing.T) {
	env := []string{"PATH=/usr/bin:/bin", "HOME=/private/fixture"}
	output, err := readInvocationArtifact(context.Background(), "/private/fixture/oap", "/private/fixture/kubeconfig", env, "file://synthetic-fixture", func(cmd *exec.Cmd) error {
		require.Equal(t, []string{"/private/fixture/oap", "--kubeconfig", "/private/fixture/kubeconfig", "artifact", "store", "get", "file://synthetic-fixture"}, cmd.Args)
		require.Equal(t, env, cmd.Env)
		_, e := io.WriteString(cmd.Stdout, "exact captured bytes\n")
		return e
	})
	require.NoError(t, err)
	require.Equal(t, "exact captured bytes\n", string(output))
}
func TestInvocationArtifactReadFailurePreservesOnlyBoundedSafeDiagnostic(t *testing.T) {
	output, err := readInvocationArtifact(context.Background(), "/private/fixture/oap", "/private/fixture/kubeconfig", nil, "https://store/?signature=never-display", func(cmd *exec.Cmd) error {
		_, _ = io.WriteString(cmd.Stdout, "partial bytes")
		_, _ = io.WriteString(cmd.Stderr, "accepts 2 arg(s), received 1\nAuthorization: Bearer never-display\nhttps://store/?signature=never-display\n"+strings.Repeat("x", 20000)+"\n"+strings.Repeat("ordinary error\n", 1000))
		return errors.New("exit status 1")
	})
	require.Nil(t, output)
	require.ErrorContains(t, err, "accepts 2 arg(s), received 1")
	require.ErrorContains(t, err, "exit status 1")
	require.NotContains(t, err.Error(), "never-display")
	require.LessOrEqual(t, len(err.Error()), 1400)
}
