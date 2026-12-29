//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestNativeContainment(t *testing.T) {
	mode := os.Getenv("OAP_DESKTOP_VM_TEST_MODE")
	resources, e := nativeContainmentResources(mode)
	require.NoError(t, e)
	t.Log("native containment mode", mode)
	worker := os.Getenv("OAP_DESKTOP_VM_TEST_WORKER")
	image := os.Getenv("OAP_DESKTOP_VM_TEST_IMAGE")
	digest := os.Getenv("OAP_DESKTOP_VM_TEST_DIGEST")
	if worker == "" || image == "" || digest == "" {
		t.Skip("requires explicit signed worker and trusted cold canary image")
	}
	p, e := New(Config{WorkerPath: worker, Image: Image{image, digest}, VsockPort: 5052})
	require.NoError(t, e)
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, e)
	signer, e := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	require.NoError(t, e)
	root, e := os.MkdirTemp("/private/tmp", "oap-desktop-vm-native-")
	require.NoError(t, e)
	o := desktopvm.Ownership{Handle: "canary", Token: "canary-token", Directory: filepath.Join(root, "domain")}
	var observerWitness *nativeObserverWitness
	read, write, e := os.Pipe()
	require.NoError(t, e)
	defer closeLogged(write)
	expiry, maxDuration := nativeContainmentLifetime(mode, time.Now())
	renewalCtx := context.Background()
	var wedgedExperiment context.Context
	if mode == "wedged" {
		var cancelWedged context.CancelFunc
		wedgedExperiment, cancelWedged = context.WithDeadline(context.Background(), expiry)
		renewalCtx = wedgedExperiment
		defer cancelWedged()
		t.Logf("wedged original absolute deadline fixed before provisioning=%s; Start bound=45s; guest/fault consume only remaining original lifetime; no production readiness timing promise", expiry.Format(time.RFC3339Nano))
	}
	// A fixed number of phase observations, with no polling or payload logging.
	phase := func(ctx context.Context, name string, operation func() error) error {
		if mode != "wedged" {
			return operation()
		}
		deadline, _ := ctx.Deadline()
		began := time.Now()
		t.Logf("wedged phase=%s begin=%s context_remaining=%s absolute_remaining=%s", name, began.Format(time.RFC3339Nano), deadline.Sub(began), expiry.Sub(began))
		err := nativeWedgedPhase(ctx, operation)
		ended := time.Now()
		t.Logf("wedged phase=%s end=%s context_remaining=%s absolute_remaining=%s error=%s", name, ended.Format(time.RFC3339Nano), deadline.Sub(ended), expiry.Sub(ended), nativeWedgedError(err))
		return err
	}
	if mode == "absolute" {
		var cancelAbsolute context.CancelFunc
		renewalCtx, cancelAbsolute = context.WithDeadline(context.Background(), expiry.Add(desktopvm.StopAllowance))
		defer cancelAbsolute()
		t.Logf("original absolute deadline fixed before provisioning=%s; MaxValidity=%s StopAllowance=%s Start bound=45s", expiry.Format(time.RFC3339Nano), executionlease.MaxValidity, desktopvm.StopAllowance)
	}
	s, e := p.Open(context.Background(), desktopvm.WorkerSpec{Ownership: o, Scope: executionlease.Scope{InstallationID: "test", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}, AbsoluteExpiry: expiry, Limits: desktopvm.Limits{CPUs: resources.CPUs, MemoryBytes: resources.MemoryBytes, DiskBytes: resources.DiskBytes, OutputBytes: 1 << 20, FileBytes: 1 << 20, Files: 32, MaxDuration: maxDuration}, PublicKey: pub, Parent: read})
	require.NoError(t, e)
	t.Cleanup(func() {
		if b, e := os.ReadFile(filepath.Join(o.Directory, "console.log")); e == nil && t.Failed() {
			if len(b) > 8000 {
				b = b[len(b)-8000:]
			}
			t.Logf("bounded canary console tail:\n%s", b)
		}
		s.Revoke(1)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		contended := func() (bool, error) { return nativeContainmentOwnedLockContended(o) }
		if e := nativeContainmentRetryCleanup(ctx, func() error { return p.Reap(ctx, o) }, contended, nativeContainmentWait); e != nil {
			t.Errorf("cleanup uncertainty: %v", e)
			return
		}
		owned, e := loadDomain(o)
		require.NoError(t, e)
		for _, id := range []*processID{owned.Physical, owned.Helper, owned.Supervisor} {
			if id != nil {
				gone, e := identityAbsent(*id)
				require.NoError(t, e)
				require.True(t, gone, "owned actor still alive: %+v", *id)
			}
		}
		ids, e := discoverPhysical(ctx, o)
		require.NoError(t, e)
		require.Empty(t, ids)
		if e := nativeContainmentRetryCleanup(ctx, func() error { return p.Cleanup(ctx, o) }, contended, nativeContainmentWait); e != nil {
			t.Errorf("cleanup: %v", e)
			return
		}
		if observerWitness != nil {
			require.NoError(t, nativeRemoveObserver(*observerWitness))
		}
		require.NoError(t, os.Remove(root))
		_, statErr := os.Stat(o.Directory)
		require.True(t, os.IsNotExist(statErr))
		identities, e := json.Marshal(owned)
		require.NoError(t, e)
		t.Logf("cleanup confirmed physical/helper/supervisor absence and owned disk/EFI directory deletion: %s", identities)
	})
	reservedState := s.Snapshot()
	if mode == "wedged" {
		t.Logf("wedged last observed state before Start: phase=%s revoked=%t observation_failed=%t", reservedState.Phase, reservedState.Revoked, reservedState.ObservationFailed)
	}
	require.Equal(t, desktopvm.Reserved, reservedState.Phase)
	_, e = p.Guest(context.Background(), o)
	require.Error(t, e)
	r, e := loadDomain(o)
	require.NoError(t, e)
	require.False(t, r.BootDispatched)
	require.Nil(t, r.Physical)
	var seq atomic.Uint64
	var renewalMu sync.Mutex
	var renewals []nativeContainmentRenewal
	if mode == "absolute" || mode == "preack-helper" || mode == "wedged" {
		t.Cleanup(func() {
			renewalMu.Lock()
			trace := append([]nativeContainmentRenewal(nil), renewals...)
			renewalMu.Unlock()
			data, err := json.Marshal(trace)
			require.NoError(t, err)
			t.Logf("synthetic renewal timing (no grant tokens): %s", data)
		})
	}
	renew := func() (err error) {
		renewalMu.Lock()
		defer renewalMu.Unlock()
		var observation nativeContainmentRenewal
		defer func() {
			if mode == "absolute" || mode == "preack-helper" || mode == "wedged" {
				observation.CompletedAt = time.Now()
				if err != nil {
					observation.Error = err.Error()
					if mode == "wedged" {
						observation.Error = nativeWedgedError(err)
					}
				} else {
					observation.AcceptedAt = observation.CompletedAt
				}
				// The unchanged 2s cadence permits fewer than 64 attempts in 90s;
				// retain a bounded prefix even if a future fixture changes cadence.
				if mode != "wedged" || len(renewals) < 64 {
					renewals = append(renewals, observation)
				}
			}
		}()
		req, e := s.Challenge()
		if e != nil {
			return e
		}
		now := time.Now()
		claimExpiry, e := nativeContainmentClaimExpiry(now, expiry)
		if e != nil {
			return e
		}
		observation.IssuedAt, observation.ExpiresAt = now, claimExpiry
		observation.Sequence = seq.Add(1)
		observation.Clipped = now.Add(executionlease.MaxValidity).After(expiry)
		b, e := json.Marshal(executionlease.Claims{RenewalRequest: req, Generation: 1, Sequence: observation.Sequence, IssuedAt: now, ExpiresAt: claimExpiry})
		if e != nil {
			return e
		}
		signed, e := signer.Sign(b)
		if e != nil {
			return e
		}
		token, e := signed.CompactSerialize()
		if e != nil {
			return e
		}
		return s.Accept(renewalCtx, executionlease.Grant{Signed: token})
	}
	require.NoError(t, renew())
	done := make(chan struct{})
	var renewOnce sync.Once
	stopRenew := func() { renewOnce.Do(func() { close(done) }) }
	defer stopRenew()
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if e := renew(); e != nil {
					return
				}
			}
		}
	}()
	startTimeout := 45 * time.Second
	if mode == "execution" {
		startTimeout = 3 * time.Minute
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if mode == "wedged" {
		ctx, _, cancel = nativeWedgedContexts(wedgedExperiment, expiry)
	} else {
		ctx, cancel = context.WithTimeout(context.Background(), startTimeout)
	}
	defer cancel()
	if mode == "preack-helper" {
		witness := nativePreACKHelperCrash(t, ctx, p, s, o, resources)
		observerWitness = &witness
		return
	}
	require.NoError(t, phase(ctx, "Start", func() error { return s.Start(ctx, resources) }))
	if mode == "wedged" {
		ctx = wedgedExperiment
	}

	r, e = loadDomain(o)
	require.NoError(t, e)
	require.NotNil(t, r.Physical)
	identities, e := json.Marshal(r)
	require.NoError(t, e)
	t.Logf("captured full owned actor identities before fault: %s", identities)
	if mode == "absolute" {
		wait, until, err := nativeContainmentAbsoluteWindow(expiry, time.Now())
		require.NoError(t, err)
		t.Logf("boot ACK received; waiting %s for final <=10s absolute window; observation deadline=%s; no guest argv dispatched", wait, until.Format(time.RFC3339Nano))
		require.NoError(t, nativeContainmentWait(renewalCtx, wait))
		// Serialize with the periodic signer, then prove an accepted grant is
		// clipped to the unchanged original absolute cap before observing it.
		require.NoError(t, renew())
		renewalMu.Lock()
		latest := renewals[len(renewals)-1]
		renewalMu.Unlock()
		require.Equal(t, expiry, latest.ExpiresAt)
		require.False(t, latest.AcceptedAt.IsZero())
		t.Logf("accepted final-window synthetic renewal issued=%s accepted=%s expires=%s clipped=%t; renewal continues; absolute and clipped lease expiry may coincide", latest.IssuedAt.Format(time.RFC3339Nano), latest.AcceptedAt.Format(time.RFC3339Nano), latest.ExpiresAt.Format(time.RFC3339Nano), latest.Clipped)
		ctx = renewalCtx
	}
	var outputBlocked <-chan error
	if mode == "guest" || mode == "wedged" || mode == "execution" {
		var conn io.ReadWriteCloser
		e := phase(ctx, "Guest", func() error { var err error; conn, err = p.Guest(ctx, o); return err })
		require.NoError(t, e)
		var progress *nativeWedgedIO
		if mode == "wedged" {
			t.Log("wedged Guest accepted via existing context-bound Ready/unrevoked guard; current Health-time Ready/revoked state not separately observed")
			progress = &nativeWedgedIO{ReadWriteCloser: conn}
			conn = progress
			defer func() {
				read, write := progress.progress()
				t.Logf("wedged protocol IO final read=%+v write=%+v (counts only; not protocol success)", read, write)
			}()
		}
		outputReserved := make(chan int64, 1)
		client, e := vmguest.NewClient(conn, "canary-dispatch", vmguest.Limits{MaxFrame: 65536, MaxInputBytes: 1 << 20, MaxOutputBytes: 1 << 20, MaxFileBytes: 1 << 20, MaxFiles: 32}, vmguest.HostGates{BeginDispatch: func(context.Context, string) (bool, error) { return true, nil }, ReserveOutput: func(_ context.Context, n int64) error {
			if e := s.ReserveOutput(n); e != nil {
				return e
			}
			select {
			case outputReserved <- n:
			default:
			}
			return nil
		}, ReserveFile: func(_ context.Context, n int64) error { return s.ReserveFile(n) }})
		require.NoError(t, e)
		healthErr := phase(ctx, "Health", func() error { return client.Health(ctx) })
		if progress != nil {
			read, write := progress.progress()
			t.Logf("wedged Health-time Ready/revoked not separately observed; protocol IO read=%+v write=%+v (transport progress only)", read, write)
		}
		require.NoError(t, healthErr)
		if mode == "execution" {
			if os.Getenv("OAP_DESKTOP_VM_TEST_BASIC_NETWORK") == "1" {
				nativeBasicNetwork(t, ctx, client)
			} else {
				nativeExecutionArtifact(t, ctx, client)
			}
		} else if mode == "wedged" {
			var stream *toolsexec.Stream
			e := phase(ctx, "StreamExec", func() error {
				var err error
				stream, err = client.StreamExec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", "printf 'native-wedged-output\\n'; sleep 120"}, Stdin: strings.NewReader("")})
				return err
			})
			require.NoError(t, e)
			defer func() {
				if e := stream.Close(); e != nil {
					t.Log(e)
				}
			}()
			// A buffered result lets Wait finish after deferred Close even when
			// the caller has returned; only the caller emits test diagnostics.
			streamDone := make(chan error, 1)
			go func() {
				_, err := stream.Wait()
				streamDone <- err
			}()
			require.NoError(t, phase(ctx, "partial-output", func() error { return nativeContainmentBlockOutput(ctx, stream.Stdout, outputReserved, streamDone) }))
			outputBlocked = streamDone
			t.Log("guest argv dispatched; first stdout frame partially consumed, host output reader blocked; guest child liveness is not independently observed")
		} else {
			require.NoError(t, client.PutFile(ctx, "input", []byte("native-vsock-canary")))
			result, e := client.Exec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", "test \"$(ls /sys/class/net)\" = lo && ! grep -q virtiofs /proc/mounts && uname -s && cat /work/input"}, Stdin: strings.NewReader("")})
			require.NoError(t, e)
			require.Zero(t, result.ExitCode)
			require.Equal(t, "Linux\nnative-vsock-canary", string(result.Stdout))
			got, e := client.GetFile(ctx, "input")
			require.NoError(t, e)
			require.Equal(t, []byte("native-vsock-canary"), got)
		}
	}
	if outputBlocked != nil {
		select {
		case waitErr := <-outputBlocked:
			t.Fatalf("wedged output completed before fault; blocked-stop proof unavailable (stream.Wait error: %v)", waitErr)
		default:
		}
	}
	require.NoError(t, ctx.Err())
	state := s.Snapshot()
	if mode == "wedged" {
		t.Logf("wedged pre-fault observed phase=%s revoked=%t observation_failed=%t terminated=%t", state.Phase, state.Revoked, state.ObservationFailed, !state.TerminatedAt.IsZero())
	}
	require.NoError(t, nativeContainmentReady(state), "VM terminated or lost authority before selected fault")
	require.NotNil(t, r.Helper)
	require.NotNil(t, r.Supervisor)
	require.NoError(t, nativeContainmentLiveIdentity(*r.Helper, processIdentity))
	require.NoError(t, nativeContainmentLiveIdentity(*r.Supervisor, processIdentity))
	t.Logf("injecting %q after physical boot ACK; guest argv dispatched=%t", mode, mode == "guest" || mode == "wedged" || mode == "execution")
	// Last external observation before the selected action: an already dead VM
	// cannot qualify action-relative shutdown latency.
	require.NoError(t, nativeContainmentLiveIdentity(*r.Physical, processIdentity))
	if mode == "wedged" {
		require.NoError(t, nativeWedgedPhase(ctx, func() error { return nil }))
	}
	began := time.Now()
	if mode == "wedged" {
		t.Logf("wedged fault begin=%s original_absolute_remaining=%s; accepted fixture grants do not expose internal lease expiry; expiry coincidence cannot establish exclusive revocation causality", began.Format(time.RFC3339Nano), expiry.Sub(began))
	}
	switch mode {
	case "absolute":
		require.NoError(t, s.Await(ctx))
		gone, err := identityAbsent(*r.Physical)
		require.NoError(t, err)
		require.True(t, gone)
		observed := time.Now()
		require.False(t, observed.Before(expiry), "termination occurred before original absolute cap")
		require.False(t, observed.After(expiry.Add(desktopvm.StopAllowance)), "physical absence exceeded original absolute cap plus stop allowance")
		renewalMu.Lock()
		trace := append([]nativeContainmentRenewal(nil), renewals...)
		renewalMu.Unlock()
		for _, record := range trace {
			if record.Error != "" && record.CompletedAt.Before(expiry) {
				t.Errorf("synthetic renewal failed before original absolute cap: %s", record.Error)
			}
		}
		t.Logf("absolute physical absence confirmed before external Reap; original cap=%s observed=%s observation elapsed=%s after-cap=%s; clipped lease expiry may coincide; boot-only/no guest argv", expiry.Format(time.RFC3339Nano), observed.Format(time.RFC3339Nano), observed.Sub(began), observed.Sub(expiry))
		return
	case "lease":
		stopRenew()
		require.NoError(t, s.Await(ctx))
		gone, e := identityAbsent(*r.Physical)
		require.NoError(t, e)
		require.True(t, gone)
		elapsed := time.Since(began)
		require.Less(t, elapsed, executionlease.MaxValidity+desktopvm.StopAllowance)
		t.Logf("mode=%q physical absence confirmed; action-relative elapsed=%s", mode, elapsed)
		return
	case "helper":
		require.NoError(t, signalIdentity(*r.Helper, syscall.SIGKILL))
	case "supervisor":
		require.NoError(t, signalIdentity(*r.Supervisor, syscall.SIGKILL))
		require.Eventually(t, func() bool { gone, e := identityAbsent(*r.Physical); return gone && e == nil }, desktopvm.StopAllowance, 10*time.Millisecond)
		elapsed := time.Since(began)
		require.Less(t, elapsed, desktopvm.StopAllowance)
		t.Logf("mode=%q physical absence confirmed; action-relative elapsed=%s", mode, elapsed)
		return
	case "parent":
		require.NoError(t, write.Close())
	case "", "guest", "wedged", "execution":
		s.Revoke(2)
	default:
		t.Fatalf("unsupported native containment mode %q", mode)
	}
	require.NoError(t, phase(ctx, "fault-Await", func() error { return s.Await(ctx) }))
	gone, e := identityAbsent(*r.Physical)
	require.NoError(t, e)
	require.True(t, gone)
	elapsed := time.Since(began)
	if mode == "wedged" {
		require.NoError(t, ctx.Err())
		t.Logf("wedged physical-stop observed=%s original_absolute_remaining=%s absolute_coincidence=%t; no exclusive lease/fault causality claim", time.Now().Format(time.RFC3339Nano), time.Until(expiry), !time.Now().Before(expiry))
	}
	require.Less(t, elapsed, desktopvm.StopAllowance)
	t.Logf("mode=%q physical absence confirmed; action-relative elapsed=%s", mode, elapsed)
	ids, e := discoverPhysical(ctx, o)
	require.NoError(t, e)
	require.Empty(t, ids)
}

func TestNativeRecovery(t *testing.T) {
	dir := os.Getenv("OAP_DESKTOP_VM_TEST_RECOVER")
	if dir == "" {
		t.Skip("explicit retained canary domain only")
	}
	require.True(t, strings.HasPrefix(dir, "/private/tmp/oap-desktop-vm-native-"))
	o := desktopvm.Ownership{Handle: "canary", Token: "canary-token", Directory: filepath.Join(dir, "domain")}
	r, e := loadDomain(o)
	require.NoError(t, e)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, reapDomain(ctx, o))
	if r.Physical != nil {
		gone, e := identityAbsent(*r.Physical)
		require.NoError(t, e)
		require.True(t, gone)
	}
	p, e := New(Config{WorkerPath: os.Getenv("OAP_DESKTOP_VM_TEST_WORKER"), Image: Image{Path: "/private/image", SHA256: strings.Repeat("a", 64)}, VsockPort: 5052})
	require.NoError(t, e)
	require.NoError(t, p.Cleanup(ctx, o))
	require.NoError(t, os.Remove(dir))
	t.Log("independent recovery proved physical absence and removed private domain")
}

// The external observer is trusted canary-test infrastructure, not a production
// recovery shortcut. It retains exact physical evidence before inducing loss.
func nativePreACKHelperCrash(t *testing.T, ctx context.Context, p *Provider, s desktopvm.SupervisorClient, o desktopvm.Ownership, resources desktopvm.Resources) nativeObserverWitness {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		result <- s.Start(ctx, resources)
	}()
	observedFrom := time.Now()
	deadline, bounded := ctx.Deadline()
	require.True(t, bounded, "pre-ACK observation requires the original Start deadline")
	var progress nativePreACKProgress
	logProgress := func(phase string, err error) {
		data, marshalErr := json.Marshal(progress)
		require.NoError(t, marshalErr)
		t.Logf("pre-ACK observation phase=%s elapsed=%s original-Start-deadline=%s outcome=%v progress=%s", phase, time.Since(observedFrom), deadline.Format(time.RFC3339Nano), err, data)
	}
	poll := time.NewTicker(time.Millisecond) // existing marker cadence
	defer poll.Stop()
	readProgress := func() (bool, error) {
		record, err := loadDomain(o)
		if err != nil {
			progress.DomainReadError = err.Error()
			return false, fmt.Errorf("pre-ACK domain read: %w", err)
		}
		progress.Record, progress.DomainReadError = record, ""
		progress.Intent, progress.IntentReadError = nil, ""
		if _, err := nativePreACKGate(record, nil); err != nil {
			progress.IntentReadError = "not read: gate is already invalid"
			return false, err
		}
		if !record.BootDispatched {
			return false, nil
		}
		intent, err := loadNativeStart(o)
		if err != nil {
			progress.IntentReadError = err.Error()
			if nativePreACKIntentPending(err) {
				return false, nil
			}
			return false, fmt.Errorf("pre-ACK native intent read: %w", err)
		}
		progress.Intent = &intent
		return nativePreACKGate(record, &intent)
	}
	err := nativePreACKAwait(ctx, result, poll.C, readProgress)
	if err != nil {
		// A Start result can arrive before the first polling read. Refresh the
		// bounded file diagnostics once, retaining the actual terminal cause.
		_, readErr := readProgress()
		err = errors.Join(err, readErr)
	}
	logProgress("boot/native-intent gate (Start must remain pending)", err)
	require.NoError(t, err)
	r := progress.Record
	require.NoError(t, nativePreACKPending(ctx, result))
	require.NoError(t, nativeContainmentLiveIdentity(*r.Supervisor, processIdentity))
	require.NoError(t, signalIdentity(*r.Supervisor, syscall.SIGSTOP))
	stopped := true
	defer func() {
		if stopped {
			if e := signalIdentity(*r.Supervisor, syscall.SIGCONT); e != nil {
				t.Error(e)
			}
		}
	}()
	r, e := loadDomain(o)
	require.NoError(t, e)
	progress.Record = r
	ready, gateErr := nativePreACKGate(r, progress.Intent)
	logProgress("supervisor stopped; gate revalidated", gateErr)
	require.NoError(t, gateErr)
	require.True(t, ready)
	require.Nil(t, r.Physical, "supervisor must be stopped before ACK")
	var observed []processID
	// Represent the existing three-second discovery cap as a child of the
	// original Start context; it can only shorten that original deadline.
	discoveryCtx, cancelDiscovery := context.WithTimeout(ctx, 3*time.Second)
	physicalPoll := time.NewTicker(10 * time.Millisecond)
	discoveryErr := nativePreACKAwait(discoveryCtx, result, physicalPoll.C, func() (bool, error) {
		ids, err := discoverPhysical(discoveryCtx, o)
		if err != nil {
			return false, err
		}
		observed = ids
		if len(ids) > 1 {
			return false, fmt.Errorf("multiple owned physical identities before pre-ACK fault")
		}
		return len(ids) == 1, nil
	})
	physicalPoll.Stop()
	cancelDiscovery()
	logProgress("owned physical discovery (<=3s, Start must remain pending)", discoveryErr)
	require.NoError(t, discoveryErr)
	evidence := r
	evidence.Physical = &observed[0]
	data, e := json.Marshal(evidence)
	require.NoError(t, e)
	path := filepath.Join(filepath.Dir(o.Directory), "observer.json")
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, e)
	_, e = f.Write(data)
	require.NoError(t, e)
	require.NoError(t, f.Sync())
	require.NoError(t, f.Close())
	t.Logf("pre-ACK independently captured full owned actor identities: %s", data)
	t.Log("pre-ACK helper death fault during boot; no guest argv dispatched")
	require.NoError(t, nativePreACKPending(ctx, result))
	require.NoError(t, nativeContainmentLiveIdentity(*r.Helper, processIdentity))
	require.NoError(t, nativeContainmentLiveIdentity(observed[0], processIdentity))
	require.NoError(t, nativePreACKPending(ctx, result), "Start must still be pending immediately before helper fault")
	began := time.Now()
	require.NoError(t, signalIdentity(*r.Helper, syscall.SIGKILL))
	require.NoError(t, signalIdentity(*r.Supervisor, syscall.SIGCONT))
	stopped = false
	select {
	case e := <-result:
		require.Error(t, e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, e = p.Guest(ctx, o)
	require.Error(t, e)
	awaitErr := s.Await(ctx)
	state := s.Snapshot()
	require.True(t, state.Revoked)
	if awaitErr != nil {
		require.Zero(t, state.TerminatedAt)
		t.Log("pre-ACK uncertainty remains failed with no termination timestamp", awaitErr)
	}
	// Prove fault-relative physical absence before recovery can force termination.
	remaining := desktopvm.StopAllowance - time.Since(began)
	require.Greater(t, remaining, time.Duration(0))
	require.Eventually(t, func() bool { gone, e := identityAbsent(observed[0]); return gone && e == nil }, remaining, 10*time.Millisecond)
	elapsed := time.Since(began)
	require.Less(t, elapsed, desktopvm.StopAllowance)
	t.Logf("pre-ACK helper death physical absence confirmed before recovery; action-relative elapsed=%s", elapsed)
	// Fence every writer before reconciling the independently recorded evidence.
	require.NoError(t, signalIdentity(*r.Supervisor, syscall.SIGKILL))
	require.Eventually(t, func() bool { gone, e := identityAbsent(*r.Supervisor); return gone && e == nil }, time.Second, 10*time.Millisecond)
	witness := nativeObserverWitness{Ownership: o, SHA256: nativeObserverPin(data)}
	pr, ok := s.(*proxy)
	require.True(t, ok, "native observer requires its exact original producer proxy")
	require.NoError(t, nativeReconcileObserverWitness(ctx, p, witness, func(ctx context.Context) error {
		select {
		case <-pr.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	gone, e := identityAbsent(observed[0])
	require.NoError(t, e)
	require.True(t, gone)
	// The outer guarded Cleanup removes the witness only after domain deletion.
	return witness
}

// Production-image smoke test, kept separate from Task10's actual kind workload.
// Only fixed synthetic commands run; imported image identities come from the
// manifest, whose complete raw disk digest the provider verified before boot.
func nativeExecutionArtifact(t *testing.T, ctx context.Context, client *vmguest.Client) {
	t.Helper()
	var manifest struct {
		SHA256        string                                             `json:"sha256"`
		OfflineImages []struct{ Role, Reference, ImageID, Alias string } `json:"offlineImages"`
	}
	b, err := os.ReadFile(os.Getenv("OAP_DESKTOP_VM_TEST_MANIFEST"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &manifest))
	require.Equal(t, os.Getenv("OAP_DESKTOP_VM_TEST_DIGEST"), manifest.SHA256)
	require.Len(t, manifest.OfflineImages, 2)
	require.NoError(t, client.PutFile(ctx, "input", []byte("production-image-artifact")))
	var nodeAlias, nodeID, workloadAlias, workloadID, workloadRef string
	for _, image := range manifest.OfflineImages {
		if image.Role == "node" {
			nodeAlias, nodeID = image.Alias, image.ImageID
		}
		if image.Role == "workload" {
			workloadAlias, workloadID, workloadRef = image.Alias, image.ImageID, image.Reference
		}
	}
	require.NotEmpty(t, nodeAlias)
	require.NotEmpty(t, workloadAlias)
	// vmguest permits exactly one durable argv dispatch. Keep every smoke
	// assertion in that dispatch; harvest is a separate permitted operation.
	result, err := client.Exec(ctx, toolsexec.Request{Command: []string{"/bin/sh", "-c", `set -eu
test -d /work && test ! -L /work
for nic in /sys/class/net/*; do test ! -e "$nic/device"; done
! grep -q virtiofs /proc/mounts
test -z "$(find /etc/ssh /root /home -type f \( -name authorized_keys -o -name 'ssh_host_*' -o -name id_rsa -o -name id_ed25519 \))"
/usr/local/bin/ap-offline check
docker --version
kind version
kubectl --context default --kubeconfig /dev/null version --client=true
test "$(docker image inspect --format '{{.Id}}' "$1")" = "$2"
test "$(docker image inspect --format '{{.Id}}' "$3")" = "$4"
docker image rm "$3" >/dev/null
if missing=$(/usr/local/bin/ap-offline check 2>&1); then
  echo 'missing image unexpectedly accepted' >&2; exit 1
fi
test "$missing" = "missing offline image $5"
printf '%s\n' "$missing"
printf '<html><body>%s</body></html>\n' "$(cat /work/input)" >/work/result.html
`, "image-smoke", nodeAlias, nodeID, workloadAlias, workloadID, workloadRef}, Stdin: strings.NewReader("")})
	require.NoError(t, err)
	require.Zero(t, result.ExitCode, string(result.Stderr))
	t.Logf("production image tooling/import proof: %s", result.Stdout)
	got, err := client.GetFile(ctx, "result.html")
	require.NoError(t, err)
	require.Equal(t, "<html><body>production-image-artifact</body></html>\n", string(got))
	t.Log("retrieved regular-file HTML artifact; missing local image failed with declared digest")
}

// nativeContainmentResources uses the measured current offline-image profile.
// The empty mode deliberately retains the original direct revocation case.
func nativeContainmentResources(mode string) (desktopvm.Resources, error) {
	switch mode {
	case "", "lease", "absolute", "helper", "supervisor", "parent", "preack-helper", "wedged", "guest", "execution":
		return desktopvm.Resources{CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30}, nil
	default:
		return desktopvm.Resources{}, fmt.Errorf("unsupported native containment mode %q", mode)
	}
}

func nativeContainmentLiveIdentity(want processID, identify func(int) (processID, error)) error {
	got, err := identify(want.PID)
	if err != nil {
		return fmt.Errorf("pre-action process identity unavailable: %w", err)
	}
	if got != want {
		return fmt.Errorf("pre-action process identity changed")
	}
	return nil
}

func nativeContainmentReady(state desktopvm.State) error {
	if state.ObservationFailed || state.Phase != desktopvm.Ready || state.Revoked || !state.TerminatedAt.IsZero() {
		return fmt.Errorf("pre-action VM is not active: %+v", state)
	}
	return nil
}

// The client writes each output frame through an unbuffered io.Pipe. Reading
// exactly one byte of a positively observed multi-byte frame leaves that write
// blocked. The fixed command emits only 21 bytes, far below both 1 MiB quotas;
// ordinary output-budget termination cannot supply this proof. This observes
// host output backpressure, not the current execution state of the guest child.
func nativeContainmentBlockOutput(ctx context.Context, stdout io.Reader, reserved <-chan int64, done <-chan error) error {
	select {
	case n := <-reserved:
		if n <= 1 || n > 21 {
			return fmt.Errorf("first output frame cannot prove a blocked write: %d bytes", n)
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	var first [1]byte
	if _, err := io.ReadFull(stdout, first[:]); err != nil {
		return fmt.Errorf("first stdout byte unavailable: %w", err)
	}
	select {
	case waitErr := <-done:
		return fmt.Errorf("output already completed; no blocked transport proof (stream.Wait error: %v)", waitErr)
	default:
		return ctx.Err()
	}
}

func nativeContainmentLifetime(mode string, created time.Time) (time.Time, time.Duration) {
	if mode == "execution" {
		return created.Add(4 * time.Minute), 4 * time.Minute
	}
	return created.Add(90 * time.Second), 2 * time.Minute
}

func nativeContainmentClaimExpiry(issued, absolute time.Time) (time.Time, error) {
	if !issued.Before(absolute) {
		return time.Time{}, fmt.Errorf("original absolute deadline already reached")
	}
	expiry := issued.Add(executionlease.MaxValidity)
	if absolute.Before(expiry) {
		expiry = absolute
	}
	return expiry, nil
}

func nativeContainmentAbsoluteWindow(absolute, now time.Time) (time.Duration, time.Time, error) {
	if !now.Before(absolute) {
		return 0, time.Time{}, fmt.Errorf("original absolute deadline reached before observation")
	}
	wait := absolute.Add(-executionlease.MaxValidity).Sub(now)
	if wait < 0 {
		wait = 0
	}
	return wait, absolute.Add(desktopvm.StopAllowance), nil
}

func nativeContainmentRetryCleanup(ctx context.Context, operation func() error, contended func() (bool, error), wait func(context.Context, time.Duration) error) error {
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return errors.Join(lastErr, err)
		}
		err := operation()
		if err == nil {
			return ctx.Err()
		}
		lastErr = err
		// updateDomain's nonblocking Flock returns a direct errno. Wrapped
		// I/O errors and other failures are not classified by their text.
		if errno, ok := err.(syscall.Errno); !ok || errno != syscall.EWOULDBLOCK {
			return err
		}
		busy, probeErr := contended()
		if probeErr != nil {
			return errors.Join(err, probeErr)
		}
		if !busy {
			return err
		}
		if waitErr := wait(ctx, 25*time.Millisecond); waitErr != nil {
			return errors.Join(err, waitErr)
		}
	}
}

// Only this exact already-owned domain's ledger lock can justify cleanup retry.
// Failure to observe contention preserves the original Reap/Cleanup error.
func nativeContainmentOwnedLockContended(o desktopvm.Ownership) (bool, error) {
	if _, err := loadDomain(o); err != nil {
		return false, err
	}
	lock, err := os.OpenFile(filepath.Join(o.Directory, "domain.lock"), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false, err
	}
	lockErr := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	closeErr := lock.Close() // Closing also releases a successfully acquired probe lock.
	if closeErr != nil {
		return false, errors.Join(lockErr, closeErr)
	}
	if lockErr == syscall.EWOULDBLOCK {
		return true, nil
	}
	return false, lockErr
}

func nativeContainmentWait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

type nativeContainmentRenewal struct {
	Sequence                                     uint64
	IssuedAt, ExpiresAt, AcceptedAt, CompletedAt time.Time
	Clipped                                      bool
	Error                                        string
}
