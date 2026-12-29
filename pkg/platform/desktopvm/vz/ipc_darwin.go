//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"net/rpc"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

type launch struct {
	Config         Config
	Ownership      desktopvm.Ownership
	Scope          executionlease.Scope
	AbsoluteExpiry time.Time
	Limits         desktopvm.Limits
	PublicKey      []byte
	Boot           string
	Absolute       time.Duration
	Resources      desktopvm.Resources
	Lease          LeaseUpdate
}
type Empty struct{}

func socketPair() (*os.File, *os.File, error) {
	fds, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if e != nil {
		return nil, nil, e
	}
	unix.CloseOnExec(fds[0])
	unix.CloseOnExec(fds[1])
	return os.NewFile(uintptr(fds[0]), "control-parent"), os.NewFile(uintptr(fds[1]), "control-child"), nil
}
func fileConn(f *os.File) (net.Conn, error) {
	c, e := net.FileConn(f)
	e = errors.Join(e, f.Close())
	if e != nil && c != nil {
		closeLogged(c)
	}
	return c, e
}
func writeLaunch(path string, l launch) error {
	b, e := json.Marshal(l)
	if e != nil {
		return e
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	return errors.Join(e, f.Sync(), f.Close())
}
func readLaunch(path string, recovery bool) (launch, error) {
	var l launch
	f, e := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if e != nil {
		return l, e
	}
	defer closeLogged(f)
	st, e := f.Stat()
	if e != nil {
		return l, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 64<<10 {
		return l, fmt.Errorf("invalid launch configuration")
	}
	e = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&l)
	if e != nil {
		return l, e
	}
	c, e := newHostClock()
	if e != nil {
		return l, e
	}
	if c.Boot != l.Boot || (!recovery && l.Absolute <= c.Now().Monotonic) {
		return l, fmt.Errorf("stale boot or expired launch")
	}
	if _, e = loadDomain(l.Ownership); e != nil {
		return l, e
	}
	return l, nil
}
func spawn(l launch, role, path string, parent, data *os.File, diagnostics *startupCapture) (*exec.Cmd, *rpc.Client, error) {
	a, b, e := socketPair()
	if e != nil {
		return nil, nil, e
	}
	cmd := exec.Command(l.Config.WorkerPath, "--role", role, "--launch", path)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	cmd.ExtraFiles = []*os.File{b, parent, data}
	if role == "supervisor" && diagnostics != nil {
		cmd.Stderr = diagnostics
	}
	if e = cmd.Start(); e != nil {
		closeLogged(a)
		closeLogged(b)
		return nil, nil, e
	}
	closeLogged(b)
	c, e := fileConn(a)
	if e != nil {
		return cmd, nil, e
	}
	return cmd, rpc.NewClient(c), nil
}
func rpcCall(ctx context.Context, c *rpc.Client, method string, arg, reply any) error {
	call := c.Go(method, arg, reply, make(chan *rpc.Call, 1))
	select {
	case <-ctx.Done():
		return ctx.Err()
	case done := <-call.Done:
		return done.Error
	}
}

type Provider struct {
	cfg     Config
	mu      sync.Mutex
	clients map[desktopvm.Handle]*proxy
}

func New(c Config) (*Provider, error) {
	if !filepath.IsAbs(c.WorkerPath) || c.VsockPort == 0 {
		return nil, fmt.Errorf("absolute signed worker path and fixed vsock port required")
	}
	st, e := os.Lstat(c.WorkerPath)
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return nil, fmt.Errorf("invalid worker executable")
	}
	if !filepath.IsAbs(c.Image.Path) || len(c.Image.SHA256) != 64 {
		return nil, fmt.Errorf("pinned absolute image required")
	}
	return &Provider{cfg: c, clients: map[desktopvm.Handle]*proxy{}}, nil
}

var _ desktopvm.Provider = (*Provider)(nil)

func (p *Provider) Open(ctx context.Context, s desktopvm.WorkerSpec) (desktopvm.SupervisorClient, error) {
	started := time.Now()
	parent, ok := s.Parent.(*os.File)
	if !ok {
		return nil, fmt.Errorf("independent supervisor requires an OS parent pipe")
	}
	c, e := newHostClock()
	if e != nil {
		return nil, e
	}
	n := c.Now()
	l := launch{Config: p.cfg, Ownership: s.Ownership, Scope: s.Scope, AbsoluteExpiry: s.AbsoluteExpiry, Limits: s.Limits, PublicKey: append([]byte(nil), s.PublicKey...), Boot: c.Boot, Absolute: n.Monotonic + s.AbsoluteExpiry.Sub(n.Wall)}
	parentDir := filepath.Dir(s.Ownership.Directory)
	if _, e = os.Lstat(parentDir); os.IsNotExist(e) {
		grand := filepath.Dir(parentDir)
		canonical, ce := filepath.EvalSymlinks(grand)
		if ce != nil || canonical != grand {
			return nil, fmt.Errorf("noncanonical ownership parent: %w", ce)
		}
		if e = os.Mkdir(parentDir, 0700); e != nil {
			return nil, e
		}
	} else if e != nil {
		return nil, e
	}
	if e = validateDirectory(parentDir); e != nil {
		return nil, e
	}
	if e = os.Mkdir(s.Ownership.Directory, 0700); e != nil {
		return nil, e
	}
	if e = saveDomain(domainRecord{Version: 1, Ownership: s.Ownership}); e != nil {
		return nil, e
	}
	path := filepath.Join(s.Ownership.Directory, "supervisor.json")
	if e = writeLaunch(path, l); e != nil {
		return nil, e
	}
	data, childData, e := socketPair()
	if e != nil {
		return nil, e
	}
	diagnostics := &startupCapture{}
	cmd, client, e := spawn(l, "supervisor", path, parent, childData, diagnostics)
	closeLogged(childData)
	if e != nil {
		closeLogged(data)
		return nil, e
	}
	closeLogged(parent)
	pr := &proxy{client: client, process: cmd, ownership: s.Ownership, data: data, done: make(chan struct{})}
	startSupervisorWait(cmd, l, func() {
		go func() {
			e := cmd.Wait()
			pr.mu.Lock()
			pr.processErr = e
			pr.processExitCode = cmd.ProcessState.ExitCode()
			pr.mu.Unlock()
			close(pr.done)
			closeLogged(client)
		}()
	})
	if e = pingSupervisor(ctx, diagnostics, started, pr.done, &pr.processExitCode, func(pingCtx context.Context) error {
		return rpcCall(pingCtx, client, "Supervisor.Ping", Empty{}, &Empty{})
	}); e != nil {
		closeLogged(client)
		closeLogged(data)
		return nil, e
	}
	p.mu.Lock()
	p.clients[s.Ownership.Handle] = pr
	p.mu.Unlock()
	return pr, nil
}
func (p *Provider) Reap(ctx context.Context, o desktopvm.Ownership) error {
	return p.reapUsing(ctx, o, terminateDomain, p.ensureRecovery)
}
func (p *Provider) reapUsing(ctx context.Context, o desktopvm.Ownership, terminate func(context.Context, domainRecord) error, ensureRecovery func(context.Context, desktopvm.Ownership) error) error {
	r, e := loadDomain(o)
	if os.IsNotExist(e) {
		if _, de := os.Lstat(o.Directory); os.IsNotExist(de) {
			return nil
		}
	}
	if e != nil {
		return e
	}
	expected, e := filepath.EvalSymlinks(p.cfg.WorkerPath)
	if e != nil {
		return e
	}
	for _, id := range []*processID{r.Supervisor, r.Helper} {
		if id != nil && id.Executable != expected {
			return fmt.Errorf("unrelated supervisor/helper executable; refusing signal")
		}
	}
	if r.BootDispatched && r.Physical == nil {
		if e = ensureRecovery(ctx, o); e != nil {
			return fmt.Errorf("unacknowledged launch; recovery startup uncertain: %w", e)
		}
		return fmt.Errorf("unacknowledged launch: independent recovery remains active; physical absence unconfirmed")
	}
	if e = p.stopRecovery(ctx, o); e != nil {
		return e
	}
	e = terminate(ctx, r)
	if e != nil {
		// Start may have durably dispatched after our first read. Classification
		// after fencing must use the new ledger, and retain independent recovery.
		latest, readErr := loadDomain(o)
		if readErr != nil {
			return errors.Join(e, readErr)
		}
		if latest.BootDispatched && latest.Physical == nil {
			return errors.Join(e, ensureRecovery(ctx, o))
		}
	}
	return e
}
func (p *Provider) Cleanup(ctx context.Context, o desktopvm.Ownership) error {
	return p.cleanupUsing(ctx, o, p.Reap)
}
func (p *Provider) cleanupUsing(ctx context.Context, o desktopvm.Ownership, reap func(context.Context, desktopvm.Ownership) error) (err error) {
	if e := reap(ctx, o); e != nil {
		return e
	}
	p.mu.Lock()
	pr := p.clients[o.Handle]
	delete(p.clients, o.Handle)
	p.mu.Unlock()
	if pr != nil {
		closeLogged(pr.client)
		pr.mu.Lock()
		if pr.data != nil {
			closeLogged(pr.data)
			pr.data = nil
		}
		pr.mu.Unlock()
		select {
		case <-pr.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Reap is idempotent for an already removed domain. A missing lock or
	// journal inside a still-existing directory remains uncertainty.
	if _, e := os.Lstat(o.Directory); os.IsNotExist(e) {
		return nil
	}
	locks, e := lockCleanupDomainWithRetry(ctx, o)
	if e != nil {
		return e
	}
	defer func() { err = errors.Join(err, closeCleanupLocks(locks)) }()
	r, e := loadDomain(o)
	if e != nil {
		return e
	}
	if !r.Fenced {
		return fmt.Errorf("physical absence not fenced")
	}
	entries, e := os.ReadDir(o.Directory)
	if e != nil {
		return e
	}
	allowed := map[string]bool{"domain.json": true, "domain.lock": true, "supervisor.json": true, "helper.json": true, "disk.raw": true, "efi.vars": true, "console.log": true, "reaper.json": true, "reaper.lock": true, "native-start.json": true}
	for _, f := range entries {
		if f.Type() != 0 {
			return fmt.Errorf("unknown ownership artifact %q", f.Name())
		}
		if !allowed[f.Name()] {
			if e := validatePendingDomain(o, f.Name(), r); e != nil {
				return fmt.Errorf("unknown ownership artifact %q: %w", f.Name(), e)
			}
		}
	}
	for _, lock := range locks {
		if e := validateCleanupLockPath(lock); e != nil {
			return e
		}
	}
	for _, f := range entries {
		if f.Name() == "domain.json" {
			continue
		}
		if e = os.Remove(filepath.Join(o.Directory, f.Name())); e != nil {
			return e
		}
	}
	if e = os.Remove(filepath.Join(o.Directory, "domain.json")); e != nil {
		return e
	}
	return os.Remove(o.Directory)
}

// Guest returns the one private protocol stream only after independent physical
// acknowledgement. The caller must apply vmguest HostGate before any I/O.
func (p *Provider) Guest(ctx context.Context, o desktopvm.Ownership) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	pr := p.clients[o.Handle]
	p.mu.Unlock()
	if pr == nil || pr.ownership != o {
		return nil, fmt.Errorf("unknown guest ownership")
	}
	var state desktopvm.State
	if e := rpcCall(ctx, pr.client, "Supervisor.Snapshot", Empty{}, &state); e != nil {
		return nil, e
	}
	if state.Phase != desktopvm.Ready || state.Revoked {
		return nil, fmt.Errorf("physical ownership not acknowledged")
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.data == nil {
		return nil, fmt.Errorf("guest stream already claimed")
	}
	c, e := fileConn(pr.data)
	pr.data = nil
	return c, e
}

type proxy struct {
	transport       transportPoll
	guestStartup    guestStartupPoll
	client          *rpc.Client
	process         *exec.Cmd
	ownership       desktopvm.Ownership
	data            *os.File
	done            chan struct{}
	mu              sync.Mutex
	processErr      error
	processExitCode int
}

func (p *proxy) call(method string, arg, reply any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return rpcCall(ctx, p.client, "Supervisor."+method, arg, reply)
}
func (p *proxy) Challenge() (executionlease.RenewalRequest, error) {
	var v executionlease.RenewalRequest
	e := p.call("Challenge", Empty{}, &v)
	return v, e
}
func (p *proxy) Accept(ctx context.Context, g executionlease.Grant) error {
	return rpcCall(ctx, p.client, "Supervisor.Accept", g, &Empty{})
}
func (p *proxy) Start(ctx context.Context, r desktopvm.Resources) error {
	// Cancellation fences host work before submission. Once submitted, Start
	// runs independently in the worker and still requires physical revocation.
	if err := ctx.Err(); err != nil {
		return err
	}
	return rpcCall(ctx, p.client, "Supervisor.Start", r, &Empty{})
}
func (p *proxy) Revoke(g uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.revoke(ctx, g)
}

// revoke is host-only containment. net/rpc.Go can block while submitting its
// request, before rpcCall reaches its context select. Close this exact client's
// transport on expiry so both blocked submission and reply waits are bounded.
// The watchdog is stopped or joined before returning to the binding owner.
func (p *proxy) revoke(ctx context.Context, g uint64) {
	client := p.client
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		closeLogged(client)
		close(finished)
	})
	defer func() {
		if !stop() {
			<-finished
		}
	}()
	if err := rpcCall(ctx, client, "Supervisor.Revoke", g, &Empty{}); err != nil {
		closeLogged(client)
	}
}
func (p *proxy) Snapshot() desktopvm.State {
	var s desktopvm.State
	if e := p.call("Snapshot", Empty{}, &s); e != nil {
		return desktopvm.State{Phase: desktopvm.Failed, Revoked: true, ObservationFailed: true, Error: e.Error()}
	}
	return s
}
func (p *proxy) Await(ctx context.Context) error {
	return rpcCall(ctx, p.client, "Supervisor.Await", Empty{}, &Empty{})
}
func (p *proxy) ReserveOutput(n int64) error { return p.call("ReserveOutput", n, &Empty{}) }
func (p *proxy) ReserveFile(n int64) error   { return p.call("ReserveFile", n, &Empty{}) }

func startSupervisorWait(cmd *exec.Cmd, l launch, startWait func()) {
	observeSupervisorSpawn(cmd, l)
	startWait()
}

// powerSnapshot bounds submission as well as reply wait on the exact private
// client. An observation failure is uncertainty, never successful power evidence.
func (p *proxy) powerSnapshot(parent context.Context) (PowerObservation, error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	client := p.client
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { closeLogged(client); close(finished) })
	defer func() {
		if !stop() {
			<-finished
		}
	}()
	if err := ctx.Err(); err != nil {
		closeLogged(client)
		return PowerObservation{}, err
	}
	var observation PowerObservation
	err := rpcCall(ctx, client, "Supervisor.PowerSnapshot", Empty{}, &observation)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		closeLogged(client)
		return PowerObservation{}, err
	}
	return observation, nil
}
