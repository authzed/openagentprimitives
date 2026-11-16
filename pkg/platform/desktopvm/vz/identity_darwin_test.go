//go:build darwin && arm64 && cgo

package vz

import (
	"github.com/stretchr/testify/require"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestIdentitySignalRejectsReusedPID(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	id, err := processIdentity(cmd.Process.Pid)
	require.NoError(t, err)
	defer func() {
		if e := signalIdentity(id, syscall.SIGKILL); e != nil {
			t.Log(e)
		}
		if e := cmd.Wait(); e != nil {
			t.Log(e)
		}
	}()
	wrong := id
	wrong.Version++
	require.Error(t, signalIdentity(wrong, syscall.SIGKILL))
	got, err := processIdentity(id.PID)
	require.NoError(t, err)
	require.Equal(t, id, got)
	require.NoError(t, signalIdentity(id, syscall.SIGKILL))
	require.Eventually(t, func() bool { gone, e := identityAbsent(id); return gone && e == nil }, time.Second, 10*time.Millisecond)
}
func TestHostClockSharesBootCoordinate(t *testing.T) {
	a, e := newHostClock()
	require.NoError(t, e)
	time.Sleep(time.Millisecond)
	b, e := newHostClock()
	require.NoError(t, e)
	require.Equal(t, a.Boot, b.Boot)
	require.Greater(t, b.Now().Monotonic, a.Now().Monotonic-time.Millisecond)
	require.Greater(t, a.Now().Monotonic, time.Second)
}
func TestDockerAndUnrelatedOwnershipDenied(t *testing.T) {
	for _, files := range [][]string{{"/private/test/disk.raw", "/Applications/Docker.app/file"}, {"/other/disk.raw"}, {"/private/test/disk.raw"}} {
		require.Error(t, validatePhysicalFiles(files, "/private/test/disk.raw", "/private/test/efi.vars"))
	}
	require.NoError(t, validatePhysicalFiles([]string{"/private/test/disk.raw", "/private/test/efi.vars"}, "/private/test/disk.raw", "/private/test/efi.vars"))
}

func TestAcknowledgedPhysicalIdentityMayReleaseItsEFI(t *testing.T) {
	require.NoError(t, validateAcknowledgedFiles([]string{"/private/test/disk.raw"}))
	require.NoError(t, validateAcknowledgedFiles(nil)) // exact birth remains bound after descriptor close
	require.Error(t, validateAcknowledgedFiles([]string{"/Applications/Docker.app/file"}))
}

func TestPhysicalCandidateIntersectionIgnoresInspectorDiskOnly(t *testing.T) {
	disk, efi := "/private/owned/rootfs.img", "/private/owned/efi/efivars"
	candidates := [][]string{{"/Users/fixture/Library/Containers/com.docker.docker/Data/vms/0/data/Docker.raw", disk}, {disk, efi}}
	var owned []int
	for i, files := range candidates {
		match, err := physicalCandidate(files, disk, efi)
		require.NoError(t, err)
		if match {
			owned = append(owned, i)
		}
	}
	require.Equal(t, []int{1}, owned, "a read-only Docker inspector is not an owned VM candidate")
}

func TestPhysicalCandidateDockerHoldingBothFilesFailsClosed(t *testing.T) {
	disk, efi := "/private/owned/rootfs.img", "/private/owned/efi/efivars"
	_, err := physicalCandidate([]string{"/fixture/Docker.raw", disk, efi}, disk, efi)
	require.ErrorContains(t, err, "Docker identity excluded")
}
