//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestUnknownRecoveryKeepsIndependentWatcher(t *testing.T) {
	worker := os.Getenv("OAP_DESKTOP_VM_TEST_WORKER")
	if worker == "" {
		t.Skip("explicit signed recovery process canary")
	}
	root, e := os.MkdirTemp("/private/tmp", "oap-desktop-vm-recovery-")
	require.NoError(t, e)
	dir := filepath.Join(root, "domain")
	require.NoError(t, os.Mkdir(dir, 0700))
	o := desktopvm.Ownership{Handle: "canary", Token: "token", Directory: dir}
	r := domainRecord{Version: 1, Ownership: o, BootDispatched: true}
	require.NoError(t, saveDomain(r))
	c, e := newHostClock()
	require.NoError(t, e)
	cfg := Config{WorkerPath: worker, Image: Image{Path: "/private/unused-image", SHA256: strings.Repeat("a", 64)}, VsockPort: 5052}
	require.NoError(t, writeLaunch(filepath.Join(dir, "supervisor.json"), launch{Config: cfg, Ownership: o, Boot: c.Boot, Absolute: c.Now().Monotonic - time.Second}))
	p, e := New(cfg)
	require.NoError(t, e)
	// This synthetic fixture never calls Start and cannot create a VM. Its cleanup
	// may clear the fabricated launch marker only after stopping the owned reaper.
	defer func() {
		rr, e := loadRecovery(o)
		if e == nil {
			require.NoError(t, signalIdentity(rr.Process, syscall.SIGKILL))
			require.Eventually(t, func() bool { gone, e := identityAbsent(rr.Process); return gone && e == nil }, time.Second, 10*time.Millisecond)
		} else {
			require.True(t, os.IsNotExist(e), e)
		}
		r.BootDispatched = false
		require.NoError(t, writeDomain(r)) // synthetic fixture only: no Start was ever possible
		require.NoError(t, p.Cleanup(context.Background(), o))
		require.NoError(t, os.Remove(root))
	}()
	require.ErrorContains(t, p.Reap(context.Background(), o), "unacknowledged")
	rr, e := loadRecovery(o)
	require.NoError(t, e)
	gone, e := identityAbsent(rr.Process)
	require.NoError(t, e)
	require.False(t, gone)
	r, e = loadDomain(o)
	require.NoError(t, e)
	require.False(t, r.Fenced)
	require.Nil(t, r.Physical)
}
