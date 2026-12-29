//go:build darwin && arm64 && cgo

package vz

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
)

func TestOfflineVMConfiguration(t *testing.T) {
	source := filepath.Join(t.TempDir(), "pristine.raw")
	data := make([]byte, 1<<20)
	require.NoError(t, os.WriteFile(source, data, 0600))
	sum := sha256.Sum256(data)
	image := Image{Path: source, SHA256: hex.EncodeToString(sum[:])}
	var disks, efis []string
	for _, token := range []string{"first", "second"} {
		dir := filepath.Join(t.TempDir(), token)
		require.NoError(t, os.Mkdir(dir, 0700))
		cfg, err := prepareConfiguration(image, dir, desktopvm.Resources{CPUs: 1, MemoryBytes: 512 << 20, DiskBytes: 1 << 20})
		require.NoError(t, err)
		t.Cleanup(func() { closeLogged(cfg.consoleInput); closeLogged(cfg.consoleWrite); closeLogged(cfg.consoleRead) })
		require.Empty(t, cfg.VM.NetworkDevices())
		require.Empty(t, cfg.Shares)
		require.Len(t, cfg.VM.SocketDevices(), 1)
		require.NotEqual(t, source, cfg.Disk)
		require.FileExists(t, cfg.EFI)
		disks = append(disks, cfg.Disk)
		efis = append(efis, cfg.EFI)
	}
	require.NotEqual(t, disks[0], disks[1])
	require.NotEqual(t, efis[0], efis[1])
	require.NoError(t, os.WriteFile(disks[0], []byte("private mutation"), 0600))
	got, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, data, got)
	got, err = os.ReadFile(disks[1])
	require.NoError(t, err)
	require.Equal(t, data, got)
}

func TestPristineImageMismatchNeverCreatesBootConfiguration(t *testing.T) {
	source := filepath.Join(t.TempDir(), "image")
	require.NoError(t, os.WriteFile(source, []byte("changed"), 0600))
	_, err := prepareConfiguration(Image{Path: source, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, t.TempDir(), desktopvm.Resources{CPUs: 1, MemoryBytes: 512 << 20, DiskBytes: 1 << 20})
	require.ErrorContains(t, err, "digest")
}

func TestConsoleCannotGrowPastHostCap(t *testing.T) {
	dir := t.TempDir()
	read, write, err := boundedConsole(dir)
	require.NoError(t, err)
	defer closeLogged(read)
	defer closeLogged(write)
	_, err = write.Write(make([]byte, 128<<10))
	require.NoError(t, err)
	consolePath := filepath.Join(dir, "console.log")
	require.Eventually(t, func() bool {
		st, err := os.Stat(consolePath)
		return err == nil && st.Size() == 64<<10
	}, time.Second, time.Millisecond)
	st, err := os.Stat(consolePath)
	require.NoError(t, err)
	require.Equal(t, int64(64<<10), st.Size())
}

func TestConfigurationRejectsUnsafeMaterialization(t *testing.T) {
	for _, tc := range []string{"oversize", "occupied disk", "existing EFI", "corrupt digest"} {
		t.Run(tc, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "pristine")
			data := []byte("pristine bytes")
			require.NoError(t, os.WriteFile(source, data, 0600))
			sum := sha256.Sum256(data)
			image := Image{Path: source, SHA256: hex.EncodeToString(sum[:])}
			dir := t.TempDir()
			limit := int64(len(data))
			switch tc {
			case "oversize":
				limit--
			case "occupied disk":
				require.NoError(t, os.Symlink(source, filepath.Join(dir, "disk.raw")))
			case "existing EFI":
				require.NoError(t, os.WriteFile(filepath.Join(dir, "efi.vars"), []byte("foreign EFI"), 0600))
			case "corrupt digest":
				image.SHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			}
			cfg, err := prepareConfiguration(image, dir, desktopvm.Resources{CPUs: 1, MemoryBytes: 512 << 20, DiskBytes: limit})
			require.Error(t, err)
			require.Nil(t, cfg)
			got, err := os.ReadFile(source)
			require.NoError(t, err)
			require.Equal(t, data, got)
			if tc == "existing EFI" {
				got, err = os.ReadFile(filepath.Join(dir, "efi.vars"))
				require.NoError(t, err)
				require.Equal(t, "foreign EFI", string(got))
			} else {
				_, err = os.Lstat(filepath.Join(dir, "efi.vars"))
				require.True(t, os.IsNotExist(err))
			}
		})
	}
}
