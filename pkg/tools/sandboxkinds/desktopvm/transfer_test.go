package desktopvm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDesktopGuestPathPreservesCanonicalWorkContract(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/work/in/call/input.txt", "in/call/input.txt"},
		{"/work/result.html", "result.html"},
		{"result.html", "result.html"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got, err := desktopGuestPath(tc.path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	for _, path := range []string{"", "/work", "/work/", "/workspace/result.html", "/etc/passwd", "/worker/file", "/work/../file", "/work/a/../../b", "/work/a//b", "/work/a/./b", "../file", "a\\b", "a\x00b"} {
		t.Run(path, func(t *testing.T) { _, err := desktopGuestPath(path); assert.Error(t, err) })
	}
}
