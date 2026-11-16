//go:build darwin && arm64

package desktopcmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAcceptanceHeadlessRequiresExplicitExecutionPaths(t *testing.T) {
	for _, o := range []desktopOptions{
		{AcceptanceHeadless: true},
		{AcceptanceHeadless: true, Execution: true, Support: "/private/tmp/synthetic"},
		{AcceptanceHeadless: true, Support: "/private/tmp/synthetic", Resources: "/private/tmp/resources"},
	} {
		require.Error(t, validateDesktopOptions(o))
	}
	require.NoError(t, validateDesktopOptions(desktopOptions{AcceptanceHeadless: true, Execution: true, Support: "/private/tmp/synthetic", Resources: "/private/tmp/resources"}))
	require.NoError(t, validateDesktopOptions(desktopOptions{}))
}

func TestAcceptanceLifecycleReportsReadyOnlyAfterBringUpAndReturnsCleanupFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	stopped := false
	err := runAcceptanceLifecycle(ctx, &out, func() error {
		require.Empty(t, out.String())
		cancel()
		return nil
	}, func(context.Context) error { stopped = true; return errors.New("cleanup uncertain") })
	require.True(t, stopped)
	require.Contains(t, out.String(), "desktop acceptance ready")
	require.ErrorContains(t, err, "cleanup uncertain")
}

func TestAcceptanceLifecycleFailureNeverReportsReadyAndStillStops(t *testing.T) {
	var out bytes.Buffer
	stopped := false
	err := runAcceptanceLifecycle(context.Background(), &out, func() error { return errors.New("bring-up failed") }, func(context.Context) error { stopped = true; return nil })
	require.True(t, stopped)
	require.Empty(t, out.String())
	require.ErrorContains(t, err, "bring-up failed")
}

func TestAcceptanceDirectoriesRejectOverlapAndPublicResources(t *testing.T) {
	root := t.TempDir()
	support := filepath.Join(root, "support")
	resources := filepath.Join(root, "resources")
	persistent := filepath.Join(root, "persistent")
	for _, dir := range []string{support, resources, persistent} {
		require.NoError(t, os.Mkdir(dir, 0700))
	}
	_, err := acceptanceDirectories(support, resources, persistent)
	require.NoError(t, err)
	for _, pair := range [][2]string{{persistent, resources}, {root, resources}, {support, support}, {support, persistent}} {
		_, err = acceptanceDirectories(pair[0], pair[1], persistent)
		require.Error(t, err)
	}
	alias := filepath.Join(root, "alias")
	require.NoError(t, os.Symlink(persistent, alias))
	_, err = acceptanceDirectories(alias, resources, persistent)
	require.Error(t, err)
	require.NoError(t, os.Chmod(resources, 0755))
	_, err = acceptanceDirectories(support, resources, persistent)
	require.Error(t, err)
}

func TestAcceptanceInvalidConfigurationFailsBeforeBoot(t *testing.T) {
	root := t.TempDir()
	support := filepath.Join(root, "support")
	resources := filepath.Join(root, "resources")
	require.NoError(t, os.Mkdir(support, 0700))
	require.NoError(t, os.Mkdir(resources, 0700))
	ctx := context.WithValue(context.Background(), desktopOptionsKey{}, desktopOptions{AcceptanceHeadless: true, Execution: true, Support: support, Resources: resources})
	var out bytes.Buffer
	err := runDesktop(ctx, &out, nil)
	require.ErrorContains(t, err, "acceptance requires prewritten valid configuration")
	_, err = os.Stat(filepath.Join(support, "rootfs.img"))
	require.True(t, os.IsNotExist(err))
	require.NotContains(t, out.String(), "desktop acceptance ready")
}
