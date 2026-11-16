//go:build darwin && arm64 && cgo

package vz

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type nativeObserverOps struct {
	load         func() (domainRecord, error)
	producerDone func(context.Context) error
	absent       func(processID) (bool, error)
	discover     func(context.Context) ([]processID, error)
	stopRecovery func(context.Context) error
	barrier      func() (func() error, error)
	merge        func(domainRecord) (domainRecord, error)
	contended    func() (bool, error)
	pause        func(context.Context, time.Duration) error
	reap         func(context.Context) error
}

// Only test-produced, hash-pinned pre-fault evidence may resolve this canary's
// deliberately intercepted single launch. Production unknown-launch policy is
// never used as an evidence importer and remains fail closed.
func nativeReconcileObserver(ctx context.Context, o desktopvm.Ownership, witness domainRecord, intent nativeStartIntent, worker, boot string, ops nativeObserverOps) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	current, err := ops.load()
	if err != nil {
		return err
	}
	if _, err = nativeObserverAppend(o, witness, intent, current, worker, boot); err != nil {
		return err
	}
	if err = ops.producerDone(ctx); err != nil {
		return err
	}
	proveAbsent := func() error {
		for _, id := range []*processID{witness.Supervisor, witness.Helper, witness.Physical} {
			if err := ctx.Err(); err != nil {
				return err
			}
			gone, err := ops.absent(*id)
			if err != nil {
				return err
			}
			if !gone {
				return fmt.Errorf("trusted observer actor is not positively absent: %d", id.PID)
			}
		}
		holders, err := ops.discover(ctx)
		if err != nil {
			return err
		}
		if len(holders) != 0 {
			return fmt.Errorf("owned physical holders remain; recovery cannot be stopped")
		}
		return nil
	}
	if err = proveAbsent(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = ops.stopRecovery(ctx); err != nil {
		return err
	}
	release, err := ops.barrier()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	err = nativeContainmentRetryCleanup(ctx, func() error {
		latest, err := ops.load()
		if err != nil {
			return err
		}
		next, err := nativeObserverAppend(o, witness, intent, latest, worker, boot)
		if err != nil {
			return err
		}
		if err = proveAbsent(); err != nil {
			return err
		}
		committed, err := ops.merge(next)
		if err != nil {
			return err
		}
		if committed.Physical == nil || *committed.Physical != *witness.Physical {
			return fmt.Errorf("trusted physical evidence was not committed")
		}
		return nil
	}, ops.contended, ops.pause)
	if err != nil {
		return err
	}
	return ops.reap(ctx) // the barrier remains held until guarded absence completes
}

const nativeObserverPhysicalExecutable = "/System/Library/Frameworks/Virtualization.framework/Versions/A/XPCServices/com.apple.Virtualization.VirtualMachine.xpc/Contents/MacOS/com.apple.Virtualization.VirtualMachine"

func nativeObserverBirth(id *processID, executable, boot string) bool {
	return id != nil && id.PID > 1 && id.Version != 0 && id.Unique != 0 && id.StartSeconds != 0 && id.StartMicros < 1000000 && id.Executable == executable && id.Boot != "" && id.Boot == boot
}

func nativeObserverAppend(o desktopvm.Ownership, witness domainRecord, intent nativeStartIntent, current domainRecord, worker, boot string) (domainRecord, error) {
	if witness.Version != 1 || current.Version != 1 || witness.Ownership != o || current.Ownership != o || o.Handle != "canary" || o.Token != "canary-token" || !witness.BootDispatched || !current.BootDispatched || witness.Fencing || witness.Fenced {
		return current, fmt.Errorf("trusted pre-fault observer ownership/version/launch state mismatch")
	}
	if !nativeObserverBirth(witness.Supervisor, worker, boot) || !nativeObserverBirth(witness.Helper, worker, boot) || !nativeObserverBirth(witness.Physical, nativeObserverPhysicalExecutable, boot) {
		return current, fmt.Errorf("trusted observer requires complete same-boot actor births and expected executables")
	}
	if !sameIdentity(current.Supervisor, witness.Supervisor) || !sameIdentity(current.Helper, witness.Helper) || intent.Ownership != o || intent.Helper != *witness.Helper {
		return current, fmt.Errorf("observer journal/native-intent immutable actor mismatch")
	}
	if current.Physical != nil && *current.Physical != *witness.Physical {
		return current, fmt.Errorf("physical identity conflicts")
	}
	physical := *witness.Physical
	current.Physical = &physical
	return current, nil // preserve every other journal field, including fence flags
}

func nativeObserverPin(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func nativeDecodeObserver(data []byte, pin string) (domainRecord, error) {
	var witness domainRecord
	expected, err := hex.DecodeString(pin)
	sum := sha256.Sum256(data)
	if err != nil || len(expected) != sha256.Size || !bytes.Equal(expected, sum[:]) {
		return witness, fmt.Errorf("trusted observer SHA256 pin mismatch")
	}
	if len(data) > maxCleanupSnapshotBytes {
		return witness, fmt.Errorf("trusted observer exceeds size bound")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&witness); err != nil {
		return witness, err
	}
	var extra any
	if err = decoder.Decode(&extra); err != io.EOF {
		return witness, fmt.Errorf("trusted observer must contain exactly one complete record")
	}
	canonical, err := json.Marshal(witness)
	if err != nil {
		return witness, err
	}
	if !bytes.Equal(data, canonical) || witness.Version != 1 || witness.Physical == nil || witness.Helper == nil || witness.Supervisor == nil {
		return witness, fmt.Errorf("trusted observer is not a complete canonical pre-fault record")
	}
	return witness, nil
}

type nativeObserverCase struct {
	owner                                desktopvm.Ownership
	witness, current                     domainRecord
	intent                               nativeStartIntent
	worker, boot                         string
	events                               []string
	held, committed, markedFencedAtMerge bool
	loadCount, mergeCount, probeCount    int
}

func newNativeObserverCase() *nativeObserverCase {
	c := &nativeObserverCase{owner: desktopvm.Ownership{Handle: "canary", Token: "canary-token", Directory: "/synthetic/root/domain"}, worker: "/synthetic/apvmworker", boot: "test-boot"}
	actor := func(pid int, version uint32, executable string) *processID {
		return &processID{PID: pid, Version: version, Unique: uint64(pid), StartSeconds: 1700000000, StartMicros: uint64(version), Executable: executable, Boot: c.boot}
	}
	c.current = domainRecord{Version: 1, Ownership: c.owner, Supervisor: actor(100001, 1, c.worker), Helper: actor(100002, 2, c.worker), BootDispatched: true, Fencing: true}
	c.witness = c.current
	c.witness.Fencing = false
	c.witness.Physical = actor(100003, 3, "/System/Library/Frameworks/Virtualization.framework/Versions/A/XPCServices/com.apple.Virtualization.VirtualMachine.xpc/Contents/MacOS/com.apple.Virtualization.VirtualMachine")
	c.intent = nativeStartIntent{Ownership: c.owner, Helper: *c.witness.Helper}
	return c
}

func (c *nativeObserverCase) ops() nativeObserverOps {
	return nativeObserverOps{
		load: func() (domainRecord, error) {
			c.events = append(c.events, "load")
			c.loadCount++
			return c.current, nil
		},
		producerDone: func(context.Context) error { c.events = append(c.events, "producer done"); return nil },
		absent: func(id processID) (bool, error) {
			c.events = append(c.events, fmt.Sprintf("absent:%d", id.PID))
			return true, nil
		},
		discover:     func(context.Context) ([]processID, error) { c.events = append(c.events, "empty scan"); return nil, nil },
		stopRecovery: func(context.Context) error { c.events = append(c.events, "stop owned recovery"); return nil },
		barrier: func() (func() error, error) {
			c.events = append(c.events, "barrier")
			c.held = true
			return func() error { c.events = append(c.events, "release"); c.held = false; return nil }, nil
		},
		merge: func(next domainRecord) (domainRecord, error) {
			c.events = append(c.events, "merge")
			c.mergeCount++
			c.markedFencedAtMerge = next.Fenced
			c.current = next
			c.committed = true
			return next, nil
		},
		contended: func() (bool, error) { c.probeCount++; return true, nil },
		pause:     func(context.Context, time.Duration) error { return nil },
		reap: func(context.Context) error {
			c.events = append(c.events, "guarded reap")
			if !c.held || !c.committed {
				return fmt.Errorf("reap ran outside recovery barrier or before evidence commit")
			}
			c.current.Fenced = true
			return nil
		},
	}
}

func TestNativeObserverEvidenceRequiresPinnedCompleteRecord(t *testing.T) {
	c := newNativeObserverCase()
	data, err := json.Marshal(c.witness)
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	pin := hex.EncodeToString(sum[:])
	got, err := nativeDecodeObserver(data, pin)
	require.NoError(t, err)
	require.Equal(t, c.witness, got)
	_, err = nativeDecodeObserver(data, "0000000000000000000000000000000000000000000000000000000000000000")
	require.Error(t, err)
	for _, bad := range [][]byte{nil, data[:len(data)/2], append(append([]byte(nil), data...), []byte(" {}")...), []byte(`{"Version":1}`)} {
		sum := sha256.Sum256(bad)
		_, err = nativeDecodeObserver(bad, hex.EncodeToString(sum[:]))
		require.Error(t, err)
	}
}

func TestNativeObserverEvidenceRejectsConflictsBeforeActions(t *testing.T) {
	for _, kind := range []string{"owner", "version", "helper", "native intent", "host boot", "worker executable", "physical executable", "partial birth", "fenced witness", "undispatched journal"} {
		t.Run(kind, func(t *testing.T) {
			c := newNativeObserverCase()
			switch kind {
			case "owner":
				c.witness.Ownership.Token = "other"
			case "version":
				c.witness.Version = 2
			case "helper":
				id := *c.witness.Helper
				id.Unique++
				c.witness.Helper = &id
			case "native intent":
				c.intent.Helper.Version++
			case "host boot":
				c.boot = "different-host-boot"
			case "worker executable":
				c.worker = "/other/worker"
			case "physical executable":
				id := *c.witness.Physical
				id.Executable = "/Applications/Docker.app/VM"
				c.witness.Physical = &id
			case "partial birth":
				id := *c.witness.Physical
				id.Unique = 0
				c.witness.Physical = &id
			case "fenced witness":
				c.witness.Fencing = true
			case "undispatched journal":
				c.current.BootDispatched = false
			}
			before := c.current
			err := nativeReconcileObserver(context.Background(), c.owner, c.witness, c.intent, c.worker, c.boot, c.ops())
			require.Error(t, err)
			require.False(t, c.committed)
			require.Equal(t, before, c.current)
			require.NotContains(t, c.events, "stop owned recovery")
		})
	}
}

func TestNativeObserverReconciliationFencesWritersBeforeMonotonicMerge(t *testing.T) {
	c := newNativeObserverCase()
	require.NoError(t, nativeReconcileObserver(context.Background(), c.owner, c.witness, c.intent, c.worker, c.boot, c.ops()))
	require.False(t, c.markedFencedAtMerge)
	require.Equal(t, c.witness.Physical, c.current.Physical)
	require.True(t, c.current.Fenced, "only guarded reap may finish fencing")
	require.False(t, c.held)
	index := func(event string) int {
		for i, got := range c.events {
			if got == event {
				return i
			}
		}
		t.Fatalf("missing event %s", event)
		return -1
	}
	require.Less(t, index("producer done"), index("stop owned recovery"))
	for _, id := range []*processID{c.witness.Supervisor, c.witness.Helper, c.witness.Physical} {
		require.Less(t, index(fmt.Sprintf("absent:%d", id.PID)), index("stop owned recovery"))
	}
	require.Less(t, index("empty scan"), index("stop owned recovery"))
	require.Less(t, index("stop owned recovery"), index("barrier"))
	require.Less(t, index("barrier"), index("merge"))
	require.Less(t, index("merge"), index("guarded reap"))
	require.Less(t, index("guarded reap"), index("release"))
	require.GreaterOrEqual(t, c.loadCount, 2)
}

func TestNativeObserverReconciliationRequiresPositiveAbsenceBeforeStop(t *testing.T) {
	for _, kind := range []string{"live", "reused", "uncertain", "owned holder"} {
		t.Run(kind, func(t *testing.T) {
			c := newNativeObserverCase()
			ops := c.ops()
			cause := errors.New(kind)
			if kind == "owned holder" {
				ops.discover = func(context.Context) ([]processID, error) { return []processID{*c.witness.Physical}, nil }
			} else {
				ops.absent = func(id processID) (bool, error) {
					if id != *c.witness.Physical {
						return true, nil
					}
					if kind == "live" {
						return false, nil
					}
					return false, cause
				}
			}
			err := nativeReconcileObserver(context.Background(), c.owner, c.witness, c.intent, c.worker, c.boot, ops)
			require.Error(t, err)
			if kind == "reused" || kind == "uncertain" {
				require.ErrorIs(t, err, cause)
			}
			require.False(t, c.committed)
			require.NotContains(t, c.events, "stop owned recovery")
		})
	}
}

func TestNativeObserverReconciliationRevalidatesUnderBarrier(t *testing.T) {
	c := newNativeObserverCase()
	ops := c.ops()
	load := ops.load
	ops.load = func() (domainRecord, error) {
		r, err := load()
		if c.held {
			id := *c.witness.Physical
			id.Unique++
			r.Physical = &id
		}
		return r, err
	}
	require.Error(t, nativeReconcileObserver(context.Background(), c.owner, c.witness, c.intent, c.worker, c.boot, ops))
	require.False(t, c.committed)
	require.False(t, c.held)
}

func TestNativeObserverReconciliationUsesConfirmedTypedRetry(t *testing.T) {
	for _, kind := range []string{"confirmed", "not contended", "wrapped I/O", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			c := newNativeObserverCase()
			ops := c.ops()
			merge := ops.merge
			attempts := 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ops.merge = func(next domainRecord) (domainRecord, error) {
				attempts++
				if attempts == 1 {
					if kind == "wrapped I/O" {
						return domainRecord{}, &os.PathError{Op: "read", Path: "ledger", Err: syscall.EWOULDBLOCK}
					}
					return domainRecord{}, syscall.EWOULDBLOCK
				}
				return merge(next)
			}
			ops.contended = func() (bool, error) { c.probeCount++; return kind != "not contended", nil }
			ops.pause = func(got context.Context, delay time.Duration) error {
				require.Same(t, ctx, got)
				require.Equal(t, 25*time.Millisecond, delay)
				if kind == "cancelled" {
					cancel()
					return got.Err()
				}
				return nil
			}
			err := nativeReconcileObserver(ctx, c.owner, c.witness, c.intent, c.worker, c.boot, ops)
			if kind == "confirmed" {
				require.NoError(t, err)
				require.Equal(t, 2, attempts)
				require.True(t, c.committed)
			} else {
				require.Error(t, err)
				require.Equal(t, 1, attempts)
				require.False(t, c.committed)
			}
			if kind == "wrapped I/O" {
				require.Zero(t, c.probeCount)
			}
			if kind == "cancelled" {
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorIs(t, err, syscall.EWOULDBLOCK)
			}
			require.False(t, c.held)
		})
	}
}

func TestNativeObserverEvidenceAppendsOnlyPhysicalIdentity(t *testing.T) {
	c := newNativeObserverCase()
	before := c.current
	after, err := nativeObserverAppend(c.owner, c.witness, c.intent, before, c.worker, c.boot)
	require.NoError(t, err)
	require.Equal(t, c.witness.Physical, after.Physical)
	after.Physical = before.Physical
	require.True(t, reflect.DeepEqual(before, after))
}

func TestNativeObserverReconciliationPreservesProducerAndBarrierFailures(t *testing.T) {
	for _, kind := range []string{"producer", "barrier"} {
		c := newNativeObserverCase()
		ops := c.ops()
		cause := errors.New(kind + " uncertain")
		if kind == "producer" {
			ops.producerDone = func(context.Context) error { return cause }
		} else {
			ops.barrier = func() (func() error, error) { return nil, cause }
		}
		err := nativeReconcileObserver(context.Background(), c.owner, c.witness, c.intent, c.worker, c.boot, ops)
		require.ErrorIs(t, err, cause)
		require.False(t, c.committed)
		require.NotContains(t, c.events, "guarded reap")
		if kind == "producer" {
			require.NotContains(t, c.events, "stop owned recovery")
		}
	}
}

func TestNativeObserverEvidenceReaderRejectsUnsafeMetadataAndRetainsWitness(t *testing.T) {
	for _, kind := range []string{"valid", "permissions", "symlink", "hardlink", "fifo", "oversized", "wrong pin"} {
		t.Run(kind, func(t *testing.T) {
			c := newNativeObserverCase()
			root := canonicalTemp(t)
			require.NoError(t, os.Chmod(root, 0700)) // model the real MkdirTemp canary root
			c.owner.Directory = filepath.Join(root, "domain")
			require.NoError(t, os.Mkdir(c.owner.Directory, 0700))
			c.witness.Ownership = c.owner
			data, err := json.Marshal(c.witness)
			require.NoError(t, err)
			witness := nativeObserverWitness{Ownership: c.owner, SHA256: nativeObserverPin(data)}
			path := filepath.Join(root, "observer.json")
			outside := filepath.Join(canonicalTemp(t), "target")
			require.NoError(t, os.WriteFile(outside, data, 0600))
			switch kind {
			case "symlink":
				require.NoError(t, os.Symlink(outside, path))
			case "hardlink":
				require.NoError(t, os.Link(outside, path))
			case "fifo":
				require.NoError(t, unix.Mkfifo(path, 0600))
			default:
				require.NoError(t, os.WriteFile(path, data, 0600))
			}
			if kind == "permissions" {
				require.NoError(t, os.Chmod(path, 0644))
			}
			if kind == "oversized" {
				require.NoError(t, os.WriteFile(path, make([]byte, 64<<10+1), 0600))
			}
			if kind == "wrong pin" {
				witness.SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
			}
			_, err = nativeReadObserver(witness)
			if kind == "valid" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Error(t, nativeRemoveObserver(witness), "witness must remain while domain exists")
			_, err = os.Lstat(path)
			require.NoError(t, err)
			target, err := os.ReadFile(outside)
			require.NoError(t, err)
			require.Equal(t, data, target)
			if kind == "valid" {
				require.NoError(t, os.Remove(c.owner.Directory))
				require.NoError(t, nativeRemoveObserver(witness))
				_, err = os.Lstat(path)
				require.True(t, os.IsNotExist(err))
			}
		})
	}
}
