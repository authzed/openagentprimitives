//go:build mage

package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm/diskimage"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Compare regular-file identities rather than process-wide FD counts: runtime
// poll descriptors can change independently of the packaging operation.
func desktopDiskRegularFDs(t *testing.T) map[[2]uint64]bool {
	t.Helper()
	dir, err := os.Open("/dev/fd")
	require.NoError(t, err)
	names, readErr := dir.Readdirnames(-1)
	require.NoError(t, errors.Join(readErr, dir.Close()))
	identities := map[[2]uint64]bool{}
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		require.NoError(t, err)
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); errors.Is(err, unix.EBADF) {
			continue
		} else {
			require.NoError(t, err)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			identities[[2]uint64{uint64(st.Dev), uint64(st.Ino)}] = true
		}
	}
	return identities
}

func TestDesktopStageDiskImageReplacesReadOnlyWithIndependentImage(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	data := []byte("pristine disk bytes")
	require.NoError(t, os.WriteFile(src, data, 0400))
	before, err := os.Stat(src)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dst, []byte("old"), 0400))
	old, err := os.Stat(dst)
	require.NoError(t, err)
	method, err := desktopStageDiskImage(src, dst, 0644, fmt.Sprintf("%x", sha256.Sum256(data)))
	require.NoError(t, err)
	t.Logf("materialization method: %s", method)
	if runtime.GOOS == "darwin" {
		var fs unix.Statfs_t
		require.NoError(t, unix.Statfs(dir, &fs))
		// APFS magic; assert the observed method, never infer sharing from blocks.
		if uint64(fs.Type) == 0x4253584e {
			require.Equal(t, diskimage.Clone, method)
		}
	}
	output, err := os.Stat(dst)
	require.NoError(t, err)
	require.False(t, os.SameFile(before, output))
	require.False(t, os.SameFile(old, output))
	require.Equal(t, os.FileMode(0644), output.Mode().Perm())
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, data, got)
	require.NoError(t, os.WriteFile(dst, []byte("modified output"), 0644))
	got, err = os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, data, got)
	after, err := os.Stat(src)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	require.Equal(t, os.FileMode(0400), after.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestDesktopStageDiskImageFailurePreservesDestination(t *testing.T) {
	for _, kind := range []string{"digest", "symlink", "directory", "publication"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
			require.NoError(t, os.WriteFile(src, []byte("changed disk bytes"), 0400))
			want := ""
			switch kind {
			case "digest":
				want = fmt.Sprintf("%x", sha256.Sum256([]byte("original disk bytes")))
			case "symlink":
				require.NoError(t, os.Rename(src, src+".real"))
				require.NoError(t, os.Symlink(src+".real", src))
			case "directory":
				require.NoError(t, os.Remove(src))
				require.NoError(t, os.Mkdir(src, 0700))
			}
			if kind == "publication" {
				require.NoError(t, os.Mkdir(dst, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dst, "foreign"), []byte("keep"), 0400))
			} else {
				require.NoError(t, os.WriteFile(dst, []byte("keep"), 0400))
			}
			before, err := os.Stat(dst)
			require.NoError(t, err)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			fds := desktopDiskRegularFDs(t)
			_, err = desktopStageDiskImage(src, dst, 0400, want)
			require.Error(t, err)
			require.Equal(t, fds, desktopDiskRegularFDs(t), "staging must close source and private output FDs")
			if kind == "digest" {
				require.ErrorContains(t, err, "digest mismatch")
			}
			after, err := os.Stat(dst)
			require.NoError(t, err)
			require.True(t, os.SameFile(before, after))
			path := dst
			if kind == "publication" {
				path = filepath.Join(dst, "foreign")
			}
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "keep", string(got))
			remaining, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, remaining, len(entries), "no partial stage directories")
		})
	}
}
