//go:build !darwin || !arm64 || !cgo

package vz

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestUnsupportedProviderFailsClosed(t *testing.T) {
	p, e := New(Config{})
	require.Nil(t, p)
	require.ErrorContains(t, e, "requires Apple Silicon macOS")
}
