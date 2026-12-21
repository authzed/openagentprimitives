//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type nativeObserverWitness struct {
	Ownership desktopvm.Ownership
	SHA256    string
}

func nativeObserverPrivateDirectory(path string) error {
	if err := validateDirectory(path); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("observer directory is not owned by current user")
	}
	return nil
}

func nativeObserverRootEntries(o desktopvm.Ownership) error {
	root := filepath.Dir(o.Directory)
	if filepath.Base(o.Directory) != "domain" {
		return fmt.Errorf("observer requires the fixed canary domain path")
	}
	if err := nativeObserverPrivateDirectory(root); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != "observer.json" && entry.Name() != "domain" {
			return fmt.Errorf("unknown observer-root artifact %q", entry.Name())
		}
	}
	return nil
}

func nativeReadObserver(w nativeObserverWitness) (record domainRecord, err error) {
	if err = nativeObserverRootEntries(w.Ownership); err != nil {
		return record, err
	}
	rootOwner := w.Ownership
	rootOwner.Directory = filepath.Dir(rootOwner.Directory)
	file, err := openCleanupFile(rootOwner, "observer.json", os.O_RDONLY)
	if err != nil {
		return record, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, maxCleanupSnapshotBytes+1))
	if err != nil {
		return record, err
	}
	record, err = nativeDecodeObserver(data, w.SHA256)
	if err == nil && record.Ownership != w.Ownership {
		err = fmt.Errorf("observer root ownership mismatch")
	}
	return record, err
}

func nativeRemoveObserver(w nativeObserverWitness) error {
	// Called only after guarded full domain cleanup; a changed witness, unknown
	// parent artifact, unsafe metadata or nonempty parent is never swept away.
	if _, err := os.Lstat(w.Ownership.Directory); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("owned domain still exists; retaining observer")
	}
	if _, err := nativeReadObserver(w); err != nil {
		return err
	}
	return os.Remove(filepath.Join(filepath.Dir(w.Ownership.Directory), "observer.json"))
}

func nativeObserverNoSpawnReap(p *Provider, ctx context.Context, o desktopvm.Ownership) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := p.reapUsing(ctx, o, terminateDomain, func(context.Context, desktopvm.Ownership) error {
		return fmt.Errorf("trusted observer recovery refuses to bootstrap an unknown launch")
	})
	return errors.Join(err, ctx.Err())
}

func nativeObserverLiveOps(p *Provider, o desktopvm.Ownership, worker, boot string, producerDone func(context.Context) error) nativeObserverOps {
	var held *os.File
	return nativeObserverOps{
		load:         func() (domainRecord, error) { return loadDomain(o) },
		producerDone: producerDone,
		absent:       identityAbsent,
		discover:     func(ctx context.Context) ([]processID, error) { return discoverPhysical(ctx, o) },
		stopRecovery: func(ctx context.Context) error {
			file, err := openCleanupFile(o, "reaper.json", os.O_RDONLY)
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if err = file.Close(); err != nil {
				return err
			}
			recovery, err := loadRecovery(o)
			if err != nil {
				return err
			}
			if !nativeObserverBirth(&recovery.Process, worker, boot) {
				return fmt.Errorf("recovery actor lacks expected complete same-boot worker identity")
			}
			return p.stopRecovery(ctx, o)
		},
		barrier: func() (func() error, error) {
			lock, err := openCleanupFile(o, "reaper.lock", os.O_CREATE|os.O_RDWR)
			if err != nil {
				return nil, err
			}
			if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
				err = validateCleanupLockPath(lock)
			}
			if err != nil {
				return nil, errors.Join(err, lock.Close())
			}
			held = lock
			return func() error { held = nil; return lock.Close() }, nil
		},
		merge: func(next domainRecord) (domainRecord, error) {
			if held == nil {
				return domainRecord{}, fmt.Errorf("recovery barrier is not held")
			}
			if err := validateCleanupLockPath(held); err != nil {
				return domainRecord{}, err
			}
			return beginFencing(next)
		},
		contended: func() (bool, error) { return nativeContainmentOwnedLockContended(o) },
		pause:     nativeContainmentWait,
		reap:      func(ctx context.Context) error { return nativeObserverNoSpawnReap(p, ctx, o) },
	}
}

func nativeReconcileObserverWitness(ctx context.Context, p *Provider, w nativeObserverWitness, producerDone func(context.Context) error) error {
	if err := nativeObserverPrivateDirectory(w.Ownership.Directory); err != nil {
		return err
	}
	witness, err := nativeReadObserver(w)
	if err != nil {
		return err
	}
	file, err := openCleanupFile(w.Ownership, "native-start.json", os.O_RDONLY)
	if err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	intent, err := loadNativeStart(w.Ownership)
	if err != nil {
		return err
	}
	worker, err := filepath.EvalSymlinks(p.cfg.WorkerPath)
	if err != nil {
		return err
	}
	clock, err := newHostClock()
	if err != nil {
		return err
	}
	return nativeReconcileObserver(ctx, w.Ownership, witness, intent, worker, clock.Boot, nativeObserverLiveOps(p, w.Ownership, worker, clock.Boot, producerDone))
}

// TestNativeObserverRecovery is a separately selected, explicitly pinned canary
// cleanup entry. It has no Open/Start/guest/lease path and cannot spawn recovery.
func TestNativeObserverRecovery(t *testing.T) {
	root, pin, worker := os.Getenv("OAP_DESKTOP_VM_TEST_RECOVER"), os.Getenv("OAP_DESKTOP_VM_TEST_OBSERVER_SHA256"), os.Getenv("OAP_DESKTOP_VM_TEST_WORKER")
	if root == "" && pin == "" && worker == "" {
		t.Skip("requires explicit retained canary root, trusted observer SHA256 and accepted worker")
	}
	require.NotEmpty(t, root)
	require.NotEmpty(t, pin)
	require.NotEmpty(t, worker)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.Equal(t, filepath.Clean(root), root)
	require.True(t, strings.HasPrefix(root, "/private/tmp/oap-desktop-vm-native-"))
	require.True(t, pendingDomainName("pending-"+strings.TrimPrefix(root, "/private/tmp/oap-desktop-vm-native-")), "requires a generated canary root")
	require.NoError(t, nativeObserverPrivateDirectory(root))
	owner := desktopvm.Ownership{Handle: "canary", Token: "canary-token", Directory: filepath.Join(root, "domain")}
	witness := nativeObserverWitness{Ownership: owner, SHA256: pin}
	captured, err := nativeReadObserver(witness)
	require.NoError(t, err)
	identities, err := json.Marshal(captured)
	require.NoError(t, err)
	t.Logf("explicit trusted-observer recovery root=%s pin=%s captured identities=%s; startsVM=false", root, pin, identities)
	provider, err := New(Config{WorkerPath: worker, Image: Image{Path: "/private/image", SHA256: strings.Repeat("a", 64)}, VsockPort: 5052})
	require.NoError(t, err)
	// The trusted runner has completed the old test process; no producer belongs
	// to this fresh recovery driver. The normal fault path supplies proxy.done.
	require.NoError(t, nativeReconcileObserverWitness(ctx, provider, witness, func(ctx context.Context) error { return ctx.Err() }))
	require.NoError(t, provider.cleanupUsing(ctx, owner, func(ctx context.Context, o desktopvm.Ownership) error {
		return nativeObserverNoSpawnReap(provider, ctx, o)
	}))
	require.NoError(t, ctx.Err())
	require.NoError(t, nativeRemoveObserver(witness))
	require.NoError(t, ctx.Err())
	require.NoError(t, os.Remove(root))
	t.Log("trusted-observer guarded recovery confirmed exact actor/physical absence and removed only owned domain, unchanged witness and empty parent; startsVM=false")
}
