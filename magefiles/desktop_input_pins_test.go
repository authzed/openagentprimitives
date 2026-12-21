//go:build mage

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDesktopRootfsInputsMatchAcceptanceLock(t *testing.T) {
	data, err := os.ReadFile("../build/desktop/acceptance-inputs.lock.json")
	require.NoError(t, err)
	var lock struct {
		Artifacts []struct{ Name, Version, URL, SHA256 string } `json:"artifacts"`
	}
	require.NoError(t, json.Unmarshal(data, &lock))
	got := map[string]struct{ version, url, sha string }{}
	for _, item := range lock.Artifacts {
		got[item.Name] = struct{ version, url, sha string }{item.Version, item.URL, item.SHA256}
	}
	require.Equal(t, struct{ version, url, sha string }{k3sVersion, k3sBinaryURL, k3sBinarySHA256}, got["k3s"])
	require.Equal(t, struct{ version, url, sha string }{k3sVersion, k3sAirgapImagesURL, k3sAirgapImagesSHA256}, got[k3sAirgapImagesFileName])
}

func TestDesktopRootfsRejectsCorruptCachedInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cached")
	require.NoError(t, os.WriteFile(path, []byte("wrong"), 0o600))
	require.ErrorContains(t, desktopDownloadPinned("https://example.invalid/unused", path, ubuntuCloudImageSHA256), "digest mismatch")
}
