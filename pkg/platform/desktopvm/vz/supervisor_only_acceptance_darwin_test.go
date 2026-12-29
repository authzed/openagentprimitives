//go:build darwin && arm64 && cgo && desktopvm

package vz

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type supervisorOnlyReport struct {
	Root, StartedAt, AbsoluteCutoff, ObservationAt, OpenReturnedAt, CleanupAt  string
	WorkerSHA256, ImageSHA256                                                  string
	Identity                                                                   *ProcessIdentity
	ObservationError, DomainObservationError, OpenError, CleanupError          string
	SupervisorRecordObserved, BootDispatched, HelperObserved, PhysicalObserved bool
	IdentityAbsent, DomainRemoved, CleanupFinished                             bool
	StderrAvailable                                                            bool // Recognized fixed numeric records only; never raw stderr.
	StartupRecords                                                             []startupRecord
	StartupSummary                                                             string
	StartupUnavailable, StartupDropped                                         bool
}

func supervisorProbeError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if regexp.MustCompile(`(?i)token|secret|password|signature|credential|private.?key|https?://`).MatchString(s) {
		return "[redacted diagnostic]"
	}
	if len(s) > 512 {
		return s[:512]
	}
	return s
}
func writeSupervisorProbeReport(root string, r supervisorOnlyReport) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if len(b) > 16<<10 {
		return fmt.Errorf("oversized supervisor report")
	}
	f, err := os.CreateTemp(root, ".report-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	_, e := f.Write(b)
	err = errors.Join(e, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(name, filepath.Join(root, "report.json")); err != nil {
		return err
	}
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
func supervisorProbeHash(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	_, e = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), e
}

// Opt-in diagnostic ONLY: Open/Ping, never Challenge, grants, Ensure, Prepare,
// Start or a helper/VM. Roots survive both success and uncertainty for review.
func TestNativeSupervisorOpenOnly(t *testing.T) {
	if os.Getenv("OAP_DESKTOP_VM_TEST_SUPERVISOR_ONLY") != "1" {
		t.Skip("explicit supervisor-only diagnostic opt-in required")
	}
	worker, image := os.Getenv("OAP_DESKTOP_VM_TEST_SUPERVISOR_WORKER"), os.Getenv("OAP_DESKTOP_VM_TEST_SUPERVISOR_IMAGE")
	for _, p := range []string{worker, image} {
		require.True(t, filepath.IsAbs(p))
		st, e := os.Lstat(p)
		require.NoError(t, e)
		require.True(t, st.Mode().IsRegular())
	}
	workerHash, e := supervisorProbeHash(worker)
	require.NoError(t, e)
	require.Equal(t, os.Getenv("OAP_DESKTOP_VM_TEST_SUPERVISOR_WORKER_SHA256"), workerHash)
	imageHash, e := supervisorProbeHash(image)
	require.NoError(t, e)
	require.Equal(t, os.Getenv("OAP_DESKTOP_VM_TEST_SUPERVISOR_IMAGE_SHA256"), imageHash)
	require.NoError(t, exec.Command("/usr/bin/codesign", "--verify", "--strict", worker).Run())
	expected, e := filepath.EvalSymlinks(worker)
	require.NoError(t, e)
	root, e := os.MkdirTemp("/private/tmp", "oap-desktop-vm-supervisor-open-")
	require.NoError(t, e)
	require.NoError(t, os.Chmod(root, 0700))
	t.Logf("retained supervisor-only evidence: %s", root)
	now := time.Now()
	absolute := now.Add(60 * time.Second)
	report := supervisorOnlyReport{Root: root, StartedAt: now.UTC().Format(time.RFC3339Nano), AbsoluteCutoff: absolute.UTC().Format(time.RFC3339Nano), WorkerSHA256: workerHash, ImageSHA256: imageHash}
	require.NoError(t, writeSupervisorProbeReport(root, report))
	o := desktopvm.Ownership{Handle: "supervisor-probe", Token: "supervisor-probe", Directory: filepath.Join(root, "domain")}
	p, e := New(Config{WorkerPath: worker, Image: Image{image, imageHash}, VsockPort: 5052})
	require.NoError(t, e)
	read, write, e := os.Pipe()
	require.NoError(t, e)
	old := supervisorSpawnObserver
	// Registered before Open: every observed spawn is fenced even if Open fails.
	t.Cleanup(func() {
		supervisorSpawnObserver = old
		_ = write.Close()
		_ = read.Close()
		defer func() {
			report.CleanupAt = time.Now().UTC().Format(time.RFC3339Nano)
			report.CleanupFinished = true
			if err := writeSupervisorProbeReport(root, report); err != nil {
				t.Error(err)
			}
		}()
		fail := func(err error) { report.CleanupError = supervisorProbeError(err); t.Error(report.CleanupError) }
		if report.Identity == nil {
			fail(fmt.Errorf("unknown supervisor birth; retained unresolved domain"))
			return
		}
		// Atomic audit-token signal only, after executable/parent/argv/birth checks.
		if err := signalIdentity(*report.Identity, syscall.SIGKILL); err != nil {
			fail(err)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		for {
			gone, err := identityAbsent(*report.Identity)
			if err != nil {
				fail(err)
				return
			}
			if gone {
				report.IdentityAbsent = true
				break
			}
			select {
			case <-ctx.Done():
				fail(ctx.Err())
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		if err := p.Reap(ctx, o); err != nil {
			fail(err)
			return
		}
		if err := p.Cleanup(ctx, o); err != nil {
			fail(err)
			return
		}
		_, err := os.Lstat(o.Directory)
		report.DomainRemoved = os.IsNotExist(err)
		if !report.DomainRemoved {
			fail(fmt.Errorf("domain absence unproven"))
		}
	})
	supervisorSpawnObserver = func(cmd *exec.Cmd, l launch) {
		report.ObservationAt = time.Now().UTC().Format(time.RFC3339Nano)
		observe := func() error {
			if cmd.Process == nil || cmd.Path != worker || !slices.Equal(cmd.Args, []string{worker, "--role", "supervisor", "--launch", filepath.Join(o.Directory, "supervisor.json")}) || l.Ownership != o {
				return fmt.Errorf("unexpected spawned supervisor command")
			}
			id, err := processIdentity(cmd.Process.Pid)
			if err != nil {
				return err
			}
			if id.Executable != expected {
				return fmt.Errorf("unexpected supervisor executable")
			}
			info, err := unix.SysctlKinfoProc("kern.proc.pid", id.PID)
			if err != nil {
				return err
			}
			if int(info.Eproc.Ppid) != os.Getpid() {
				return fmt.Errorf("supervisor is not our direct child")
			}
			current, err := processIdentity(id.PID)
			if err != nil {
				return err
			}
			if current != id {
				return fmt.Errorf("supervisor birth changed during observation")
			}
			report.Identity = &id
			return nil
		}
		report.ObservationError = supervisorProbeError(observe())
		if err := writeSupervisorProbeReport(root, report); err != nil {
			report.ObservationError = supervisorProbeError(err)
		}
	}
	pub, _, e := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, e)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client, openErr := p.Open(ctx, desktopvm.WorkerSpec{Ownership: o, Scope: executionlease.Scope{InstallationID: "diagnostic", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}, AbsoluteExpiry: absolute, Limits: desktopvm.Limits{CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30, MaxDuration: 90 * time.Second}, PublicKey: pub, Parent: read})
	report.OpenReturnedAt = time.Now().UTC().Format(time.RFC3339Nano)
	report.OpenError = supervisorProbeError(openErr)
	expectStartup := os.Getenv("OAP_DESKTOP_VM_TEST_SUPERVISOR_EXPECT_STARTUP") == "1"
	observeSupervisorStartup(client, &report)
	if openErr == nil && expectStartup && !report.StderrAvailable {
		// Ping has already succeeded. This bounded observation only lets the
		// existing stderr drain publish diagnostics; it is not a readiness wait.
		until := time.Now().Add(100 * time.Millisecond)
		for !report.StderrAvailable && time.Now().Before(until) {
			time.Sleep(5 * time.Millisecond)
			observeSupervisorStartup(client, &report)
		}
	}
	if record, err := loadDomain(o); err == nil {
		report.SupervisorRecordObserved = record.Supervisor != nil
		report.BootDispatched = record.BootDispatched
		report.HelperObserved = record.Helper != nil
		report.PhysicalObserved = record.Physical != nil
	} else {
		report.DomainObservationError = supervisorProbeError(err)
	}
	require.NoError(t, writeSupervisorProbeReport(root, report))
	require.Empty(t, report.ObservationError)
	require.Empty(t, report.DomainObservationError)
	require.False(t, report.BootDispatched)
	require.False(t, report.HelperObserved)
	require.False(t, report.PhysicalObserved)
	require.NoError(t, openErr)
	if expectStartup {
		require.True(t, report.StderrAvailable, "expected recognized startup frame absent; see retained report")
	}
}

func TestSupervisorProbeReportBoundsAndRedaction(t *testing.T) {
	for _, message := range []string{"token=hidden", "signature=hidden", "PRIVATE KEY hidden", "https://guest/?credential=hidden"} {
		require.Equal(t, "[redacted diagnostic]", supervisorProbeError(errors.New(message)))
	}
	require.Len(t, supervisorProbeError(errors.New(strings.Repeat("x", 1000))), 512)
	root := t.TempDir()
	r := supervisorOnlyReport{Root: root, OpenError: supervisorProbeError(errors.New("token=hidden"))}
	require.NoError(t, writeSupervisorProbeReport(root, r))
	b, e := os.ReadFile(filepath.Join(root, "report.json"))
	require.NoError(t, e)
	require.NotContains(t, string(b), "hidden")
	st, e := os.Stat(filepath.Join(root, "report.json"))
	require.NoError(t, e)
	require.Equal(t, os.FileMode(0600), st.Mode().Perm())
	r.Root = strings.Repeat("x", 17<<10)
	require.Error(t, writeSupervisorProbeReport(root, r))
}

// Test-only inspection of the existing private capture, without new runtime API.
func observeSupervisorStartup(client desktopvm.SupervisorClient, r *supervisorOnlyReport) {
	r.StderrAvailable = false
	r.StartupUnavailable = true
	r.StartupDropped = false
	r.StartupRecords = nil
	r.StartupSummary = "startup capture unavailable"
	p, ok := client.(*proxy)
	if !ok || p == nil || p.process == nil {
		return
	}
	c, ok := p.process.Stderr.(*startupCapture)
	if !ok || c == nil {
		return
	}
	snapshot := c.snapshot()
	r.StartupDropped = snapshot.Dropped
	if snapshot.Unavailable || snapshot.Count == 0 {
		return
	}
	r.StartupRecords = append([]startupRecord(nil), snapshot.Records[:snapshot.Count]...)
	r.StderrAvailable = true
	r.StartupUnavailable = false
	last := snapshot.Records[snapshot.Count-1]
	r.StartupSummary = fmt.Sprintf("phase=%s count=%d lastUnixNano=%d dropped=%t", startupNames[last.Stage], snapshot.Count, last.UnixNano, snapshot.Dropped)
}

func TestSupervisorProbeStartupCaptureReport(t *testing.T) {
	var c startupCapture
	client := &proxy{process: &exec.Cmd{Stderr: &c}}
	var r supervisorOnlyReport
	observeSupervisorStartup(client, &r)
	require.True(t, r.StartupUnavailable)
	require.False(t, r.StderrAvailable)
	_, _ = c.Write([]byte("token=never-report\n" + strings.Repeat(startupTestLine(startupRPCServe, 9223372036854775807), 20)))
	observeSupervisorStartup(client, &r)
	require.True(t, r.StderrAvailable)
	require.False(t, r.StartupUnavailable)
	require.True(t, r.StartupDropped)
	require.Len(t, r.StartupRecords, startupRecordLimit)
	require.Contains(t, r.StartupSummary, "phase=rpc-serve")
	require.LessOrEqual(t, len(r.StartupSummary), 512)
	root := t.TempDir()
	require.NoError(t, writeSupervisorProbeReport(root, r))
	data, err := os.ReadFile(filepath.Join(root, "report.json"))
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), 16<<10)
	require.NotContains(t, string(data), "never-report")
	for _, legacy := range []desktopvm.SupervisorClient{nil, &proxy{}, &proxy{process: &exec.Cmd{}}} {
		observeSupervisorStartup(legacy, &r)
		require.True(t, r.StartupUnavailable)
		require.Empty(t, r.StartupRecords)
		require.False(t, r.StderrAvailable)
	}
}
