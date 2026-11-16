//go:build darwin && arm64

package desktopcmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnsureDiskImagePreservesForeignTemporaryPath(t *testing.T) {
	resources, support := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(resources, rootfsImageName), []byte("pristine"), 0644))
	victim := filepath.Join(t.TempDir(), "foreign")
	require.NoError(t, os.WriteFile(victim, []byte("foreign bytes"), 0644))
	collision := filepath.Join(support, rootfsImageName+".tmp")
	require.NoError(t, os.Symlink(victim, collision))
	dst, err := ensureDiskImage(resources, support)
	require.NoError(t, err)
	got, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, "foreign bytes", string(got))
	st, err := os.Lstat(collision)
	require.NoError(t, err)
	require.NotZero(t, st.Mode()&os.ModeSymlink)
	got, err = os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "pristine", string(got))
	st, err = os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), st.Mode().Perm())
	require.NoError(t, os.WriteFile(dst, []byte("persistent VM writes"), 0600))
	_, err = ensureDiskImage(resources, support)
	require.NoError(t, err)
	got, err = os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "persistent VM writes", string(got))
	require.NoError(t, os.WriteFile(filepath.Join(resources, rootfsImageName), []byte("new pristine rootfs"), 0644))
	_, err = ensureDiskImage(resources, support)
	require.NoError(t, err)
	got, err = os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "new pristine rootfs", string(got))
}
