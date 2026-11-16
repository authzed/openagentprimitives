//go:build darwin

package diskimage

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCreateAPFSCloneIsolationAndPinnedSource(t *testing.T) {
	source := sourceFile(t)
	_, err := source.Seek(4, io.SeekStart)
	require.NoError(t, err)
	require.NoError(t, os.Rename(source.Name(), source.Name()+".old"))
	require.NoError(t, os.WriteFile(source.Name(), []byte("replacement"), 0600))
	var clones []*os.File
	for range 2 {
		out, method, err := Create(source, filepath.Join(t.TempDir(), "disk"), 100, RequireClone)
		if cloneUnsupported(err) {
			t.Skipf("filesystem does not support cloning: %v", err)
		}
		require.NoError(t, err)
		require.Equal(t, Clone, method)
		defer out.Close()
		clones = append(clones, out)
		st, err := out.Stat()
		require.NoError(t, err)
		original, err := source.Stat()
		require.NoError(t, err)
		require.False(t, os.SameFile(original, st))
		require.Equal(t, os.FileMode(0600), st.Mode().Perm())
		data, err := io.ReadAll(out)
		require.NoError(t, err)
		require.Equal(t, "pristine bytes", string(data))
	}
	_, err = clones[0].WriteAt([]byte("PRIVATE"), 0)
	require.NoError(t, err)
	for _, f := range []*os.File{source, clones[1]} {
		data := make([]byte, 14)
		_, err := f.ReadAt(data, 0)
		require.NoError(t, err)
		require.Equal(t, "pristine bytes", string(data))
	}
	offset, err := source.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(4), offset)
}

func TestCreateAPFSCloneFromReadOnlyPristine(t *testing.T) {
	for _, mode := range []os.FileMode{0400, 0444} {
		t.Run(mode.String(), func(t *testing.T) {
			source := sourceFile(t)
			require.NoError(t, source.Chmod(mode))
			_, err := source.Seek(4, io.SeekStart)
			require.NoError(t, err)
			before, err := source.Stat()
			require.NoError(t, err)
			dst := filepath.Join(t.TempDir(), "writable.raw")
			out, method, err := Create(source, dst, 14, RequireClone)
			if cloneUnsupported(err) {
				t.Skipf("filesystem does not support cloning: %v", err)
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, out.Close()) })
			require.Equal(t, Clone, method)
			cloned, err := out.Stat()
			require.NoError(t, err)
			require.False(t, os.SameFile(before, cloned))
			require.Equal(t, os.FileMode(0600), cloned.Mode().Perm())
			offset, err := out.Seek(0, io.SeekCurrent)
			require.NoError(t, err)
			require.Zero(t, offset)
			data, err := io.ReadAll(out)
			require.NoError(t, err)
			require.Equal(t, "pristine bytes", string(data))
			_, err = out.WriteAt([]byte("PRIVATE"), 0)
			require.NoError(t, err)
			pristine := make([]byte, 14)
			_, err = source.ReadAt(pristine, 0)
			require.NoError(t, err)
			require.Equal(t, "pristine bytes", string(pristine))
			after, err := source.Stat()
			require.NoError(t, err)
			require.Equal(t, mode, after.Mode().Perm())
			require.True(t, os.SameFile(before, after))
			offset, err = source.Seek(0, io.SeekCurrent)
			require.NoError(t, err)
			require.Equal(t, int64(4), offset)
		})
	}
}

func TestCreateRejectsClonedSymlinkWithoutChangingPristineMode(t *testing.T) {
	source := sourceFile(t)
	require.NoError(t, source.Chmod(0400))
	dir := t.TempDir()
	out, _, err := create(source, filepath.Join(dir, "disk"), 14, RequireClone, func(_ *os.File, stage string) error {
		return os.Symlink(source.Name(), stage)
	})
	require.ErrorIs(t, err, unix.ELOOP)
	require.Nil(t, out)
	st, err := source.Stat()
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0400), st.Mode().Perm())
	data := make([]byte, 14)
	_, err = source.ReadAt(data, 0)
	require.NoError(t, err)
	require.Equal(t, "pristine bytes", string(data))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestCreateClosesReadOnlyCloneFDOnValidationError(t *testing.T) {
	source := sourceFile(t)
	dir := t.TempDir()
	var invalid unix.Stat_t
	out, _, err := create(source, filepath.Join(dir, "disk"), 14, RequireClone, func(_ *os.File, stage string) error {
		require.NoError(t, os.Mkdir(stage, 0700))
		return unix.Stat(stage, &invalid)
	})
	require.ErrorContains(t, err, "not regular")
	require.Nil(t, out)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	// Match the unique retired inode, rather than a process-wide FD count that
	// could change due to unrelated runtime activity.
	descriptorDir, err := os.Open("/dev/fd")
	require.NoError(t, err)
	descriptors, readErr := descriptorDir.Readdirnames(-1)
	require.NoError(t, errors.Join(readErr, descriptorDir.Close()))
	for _, entry := range descriptors {
		fd, err := strconv.Atoi(entry)
		require.NoError(t, err)
		var actual unix.Stat_t
		if err := unix.Fstat(fd, &actual); errors.Is(err, unix.EBADF) {
			continue
		} else {
			require.NoError(t, err)
		}
		require.False(t, actual.Dev == invalid.Dev && actual.Ino == invalid.Ino, "leaked cloned image descriptor %d", fd)
	}
}
