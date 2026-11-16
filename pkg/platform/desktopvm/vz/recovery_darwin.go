//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"golang.org/x/sys/unix"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

type recoveryRecord struct {
	Version   int
	Ownership desktopvm.Ownership
	Process   processID
}

func loadRecovery(o desktopvm.Ownership) (recoveryRecord, error) {
	var r recoveryRecord
	f, e := os.OpenFile(filepath.Join(o.Directory, "reaper.json"), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if e != nil {
		return r, e
	}
	defer closeLogged(f)
	st, e := f.Stat()
	if e != nil {
		return r, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 64<<10 {
		return r, fmt.Errorf("invalid recovery ownership metadata")
	}
	e = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&r)
	if e != nil {
		return r, e
	}
	if r.Version != 1 || r.Ownership != o || r.Process.PID <= 1 {
		return r, fmt.Errorf("recovery ownership mismatch")
	}
	return r, nil
}
func persistRecovery(r recoveryRecord) error {
	data, e := json.Marshal(r)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(r.Ownership.Directory, "pending-")
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	e = errors.Join(e, f.Sync(), f.Close())
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), filepath.Join(r.Ownership.Directory, "reaper.json")); e != nil {
		return e
	}
	d, e := os.Open(r.Ownership.Directory)
	if e != nil {
		return e
	}
	return errors.Join(d.Sync(), d.Close())
}
func (p *Provider) ensureRecovery(ctx context.Context, o desktopvm.Ownership) error {
	expected, e := filepath.EvalSymlinks(p.cfg.WorkerPath)
	if e != nil {
		return e
	}
	if r, e := loadRecovery(o); e == nil {
		if r.Process.Executable != expected {
			return fmt.Errorf("unrelated recovery executable")
		}
		gone, e := identityAbsent(r.Process)
		if e != nil {
			return e
		}
		if !gone {
			return nil
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	read, write, e := os.Pipe()
	if e != nil {
		return e
	}
	defer closeLogged(read)
	cmd := exec.Command(p.cfg.WorkerPath, "--role", "recovery", "--launch", filepath.Join(o.Directory, "supervisor.json"))
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	cmd.ExtraFiles = []*os.File{write}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if e = cmd.Start(); e != nil {
		closeLogged(write)
		return e
	}
	closeLogged(write)
	go func() {
		if e := cmd.Wait(); e != nil {
			slog.Info("independent VM recovery process exited", "error", e)
		}
	}()
	result := make(chan error, 1)
	go func() {
		var b [1]byte
		_, e := io.ReadFull(read, b[:])
		if e == nil && b[0] != 1 {
			e = fmt.Errorf("invalid recovery readiness")
		}
		result <- e
	}()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case e := <-result:
		return e
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("independent recovery readiness uncertain")
	}
}
func (p *Provider) stopRecovery(ctx context.Context, o desktopvm.Ownership) error {
	r, e := loadRecovery(o)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	expected, e := filepath.EvalSymlinks(p.cfg.WorkerPath)
	if e != nil {
		return e
	}
	if r.Process.Executable != expected {
		return fmt.Errorf("unrelated recovery executable")
	}
	if e = signalIdentity(r.Process, syscall.SIGKILL); e != nil {
		return e
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		gone, e := identityAbsent(r.Process)
		if e != nil {
			return e
		}
		if gone {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// runRecovery has no VM construction, lease grant, guest transport, or command
// execution path. It outlives the recovering broker until absence is proven.
func runRecovery(l launch) error {
	lock, e := os.OpenFile(filepath.Join(l.Ownership.Directory, "reaper.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	defer closeLogged(lock)
	if e = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		return e
	}
	id, e := processIdentity(os.Getpid())
	if e != nil {
		return e
	}
	if e = persistRecovery(recoveryRecord{Version: 1, Ownership: l.Ownership, Process: id}); e != nil {
		return e
	}
	ready := os.NewFile(3, "recovery-ready")
	if _, e = ready.Write([]byte{1}); e != nil {
		slog.Info("recovering broker disconnected", "error", e)
	}
	closeLogged(ready)
	r, e := loadDomain(l.Ownership)
	if e != nil {
		return e
	}
	expected, e := filepath.EvalSymlinks(l.Config.WorkerPath)
	if e != nil {
		return e
	}
	for _, actor := range []*processID{r.Supervisor, r.Helper} {
		if actor != nil && actor.Executable != expected {
			return fmt.Errorf("unrelated recovery actor")
		}
	}
	for _, actor := range []*processID{r.Supervisor, r.Helper} {
		if actor != nil {
			if e = signalIdentity(*actor, syscall.SIGKILL); e != nil {
				return e
			}
		}
	}
	return recoverOwned(r, nativeRecoveryOps())
}

type recoveryOps struct {
	fence     func(domainRecord) (domainRecord, error)
	discover  func(context.Context, desktopvm.Ownership) ([]processID, error)
	signal    func(context.Context, desktopvm.Ownership, processID) error
	terminate func(context.Context, domainRecord) error
	pause     func() error
}

func nativeRecoveryOps() recoveryOps {
	return recoveryOps{beginFencing, discoverPhysical, signalPhysical, terminateDomain, func() error { time.Sleep(time.Second); return nil }}
}
func recoverOwned(r domainRecord, ops recoveryOps) error {
	for {
		// Containment precedes persistence. A failed ledger transaction must not
		// prevent discovering or killing a late physical process on any retry.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if r.Physical == nil {
			ids, e := ops.discover(ctx, r.Ownership)
			if e != nil {
				slog.Error("recovery discovery uncertain", "error", e)
			} else if len(ids) == 1 {
				r.Physical = &ids[0]
				r.BootDispatched = true
			}
		}
		if r.Physical != nil {
			if e := ops.signal(ctx, r.Ownership, *r.Physical); e != nil {
				slog.Error("recovery kill uncertain", "error", e)
			}
		}
		latest, fenceErr := ops.fence(r)
		if fenceErr != nil {
			slog.Error("recovery ownership fencing uncertain", "error", fenceErr)
		} else {
			r = latest
		}
		// terminate still signals before its own ledger transaction. Success needs
		// a fresh complete durable proof; an earlier persistence error is retained.
		e := errors.Join(fenceErr, ops.terminate(ctx, r))
		cancel()
		if e == nil {
			return nil
		}
		slog.Error("unacknowledged recovery remains uncertain", "error", e)
		if err := ops.pause(); err != nil {
			return err
		}
	}
}
