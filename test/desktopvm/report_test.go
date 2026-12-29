//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiagnosticLogRedactsSplitCredentialsAndBoundsOutput(t *testing.T) {
	var out bytes.Buffer
	w := newDiagnosticWriter(&out, 200)
	_, err := w.Write([]byte("Authorization: Bear"))
	require.NoError(t, err)
	_, err = w.Write([]byte("er private-credential\nurl=https://owned.invalid/data?signature=private-url-token\n"))
	require.NoError(t, err)
	_, err = w.Write([]byte(strings.Repeat("x", 20000) + "\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NotContains(t, out.String(), "private-credential")
	require.NotContains(t, out.String(), "private-url-token")
	require.LessOrEqual(t, out.Len(), 200)
	require.Contains(t, out.String(), "REDACTED")
}
