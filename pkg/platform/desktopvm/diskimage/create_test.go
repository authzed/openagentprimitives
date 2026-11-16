package diskimage

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func sourceFile(t *testing.T) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(p, []byte("pristine bytes"), 0644))
	f, err := os.Open(p)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	return f
}

func TestCreateFallbackClassification(t *testing.T) {
	for _, tc := range []struct {
		name     string
		errno    error
		fallback bool
	}{
		{"unsupported", syscall.ENOTSUP, true}, {"cross device", syscall.EXDEV, true},
		{"unimplemented", syscall.ENOSYS, true},
		{"permission", syscall.EACCES, false}, {"io", syscall.EIO, false},
		{"space", syscall.ENOSPC, false}, {"exists", syscall.EEXIST, false}, {"invalid", syscall.EINVAL, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, policy := range []Policy{PreferClone, RequireClone} {
				f := sourceFile(t)
				dst := filepath.Join(t.TempDir(), "disk")
				out, method, err := create(f, dst, 100, policy, func(*os.File, string) error { return tc.errno })
				if tc.fallback && policy == PreferClone {
					require.NoError(t, err)
					defer out.Close()
					require.Equal(t, Copy, method)
					got, err := io.ReadAll(out)
					require.NoError(t, err)
					require.Equal(t, "pristine bytes", string(got))
				} else {
					require.ErrorIs(t, err, tc.errno)
					require.Nil(t, out)
					_, err = os.Lstat(dst)
					require.True(t, os.IsNotExist(err))
				}
			}
		})
	}
}

func TestCreatePreservesOccupiedDestination(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "symlink"}[symlink], func(t *testing.T) {
			f := sourceFile(t)
			dir := t.TempDir()
			victim := filepath.Join(dir, "victim")
			dst := filepath.Join(dir, "disk")
			require.NoError(t, os.WriteFile(victim, []byte("foreign"), 0644))
			if symlink {
				require.NoError(t, os.Symlink(victim, dst))
			} else {
				require.NoError(t, os.WriteFile(dst, []byte("foreign"), 0644))
			}
			out, _, err := Create(f, dst, 100, PreferClone)
			require.Error(t, err)
			require.Nil(t, out)
			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			require.Equal(t, "foreign", string(got))
			if symlink {
				st, err := os.Lstat(dst)
				require.NoError(t, err)
				require.NotZero(t, st.Mode()&os.ModeSymlink)
			}
		})
	}
}

func TestCreateFallbackPinsFDAndOffset(t *testing.T) {
	f := sourceFile(t)
	_, err := f.Seek(3, io.SeekStart)
	require.NoError(t, err)
	require.NoError(t, os.Rename(f.Name(), f.Name()+".old"))
	require.NoError(t, os.WriteFile(f.Name(), []byte("replacement"), 0600))
	out, method, err := create(f, filepath.Join(t.TempDir(), "disk"), 100, PreferClone, func(*os.File, string) error { return syscall.ENOTSUP })
	require.NoError(t, err)
	defer out.Close()
	require.Equal(t, Copy, method)
	got, err := io.ReadAll(out)
	require.NoError(t, err)
	require.Equal(t, "pristine bytes", string(got))
	offset, err := f.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(3), offset)
	st, err := out.Stat()
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), st.Mode().Perm())
}

func TestCreateRejectsInvalidInputs(t *testing.T) {
	f := sourceFile(t)
	dst := filepath.Join(t.TempDir(), "disk")
	_, _, err := Create(f, dst, 100, Policy(200))
	require.Error(t, err)
	_, _, err = Create(nil, dst, 100, PreferClone)
	require.Error(t, err)
	dir, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer dir.Close()
	_, _, err = Create(dir, dst, 100, PreferClone)
	require.Error(t, err)
}

func TestCreateCleansPartialCloneAndRejectsChangedSize(t *testing.T) {
	for _, growth := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial error", true: "source growth"}[growth], func(t *testing.T) {
			f := sourceFile(t)
			dir := t.TempDir()
			dst := filepath.Join(dir, "disk")
			out, _, err := create(f, dst, 14, PreferClone, func(_ *os.File, stage string) error {
				if growth {
					return errors.Join(syscall.ENOTSUP, os.WriteFile(f.Name(), []byte("pristine bytes with growth"), 0600))
				}
				require.NoError(t, os.WriteFile(stage, []byte("partial"), 0600))
				return syscall.EIO
			})
			require.Error(t, err)
			require.Nil(t, out)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

// A materializer that trusts its own later stat instead of the caller ceiling
// would create an oversized disk after the caller had approved the old size.
func TestCreateEnforcesCallerCeilingBeforeStaging(t *testing.T) {
	for _, ceiling := range []int64{0, -1, math.MaxInt64, 14} {
		t.Run(fmt.Sprint(ceiling), func(t *testing.T) {
			source := sourceFile(t)
			approved, err := source.Stat()
			require.NoError(t, err)
			require.Equal(t, int64(14), approved.Size())
			require.NoError(t, os.WriteFile(source.Name(), []byte("grew between caller and materializer stat"), 0600))
			dir := t.TempDir()
			out, _, err := Create(source, filepath.Join(dir, "disk"), ceiling, PreferClone)
			require.Error(t, err)
			require.Nil(t, out)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestCreateRejectsOversizedClone(t *testing.T) {
	source := sourceFile(t)
	dir := t.TempDir()
	out, _, err := create(source, filepath.Join(dir, "disk"), 14, RequireClone, func(_ *os.File, stage string) error {
		return os.WriteFile(stage, []byte("oversized cloned snapshot"), 0644)
	})
	require.Error(t, err)
	require.Nil(t, out)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
