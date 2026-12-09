package apcmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStdinIsInteractive_OnlyATerminalIs covers the streams a script hands a
// command in place of a terminal. The null device is the case with a history:
// it is a character device, so a test for that alone read `</dev/null` as
// somebody at the keyboard.
func TestStdinIsInteractive_OnlyATerminalIs(t *testing.T) {
	open := func(t *testing.T, path string) *os.File {
		t.Helper()
		f, err := os.Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	cases := []struct {
		name string
		file func(t *testing.T) *os.File
	}{
		{name: "the null device: a character device, but not a terminal", file: func(t *testing.T) *os.File {
			return open(t, os.DevNull)
		}},
		{name: "a redirected regular file: not a terminal", file: func(t *testing.T) *os.File {
			path := filepath.Join(t.TempDir(), "answers")
			require.NoError(t, os.WriteFile(path, []byte("y\n"), 0o600))
			return open(t, path)
		}},
		{name: "a pipe: not a terminal", file: func(t *testing.T) *os.File {
			r, w, err := os.Pipe()
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
			return r
		}},
		{name: "no stream at all: not a terminal", file: func(*testing.T) *os.File { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.False(t, StdinIsInteractive(tc.file(t)))
		})
	}
}
