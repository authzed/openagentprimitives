//go:build darwin && arm64 && cgo

package vz

import (
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestMissingWorkerFailsClosed(t *testing.T) {
	_, err := New(Config{WorkerPath: filepath.Join(t.TempDir(), "missing"), Image: Image{Path: "/private/image", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, VsockPort: 5052})
	require.Error(t, err)
}
