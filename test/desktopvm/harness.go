//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm/diskimage"
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type runReport struct {
	StorageProfile                                                                     nativeStorageProfile
	RequiredDiskBudgetBytes, ControlLogicalImageBytes, ExperimentLogicalImageBytes     int64
	StorageSamples                                                                     storageMeasurements
	StartupInventoryReady, StartupInventoryCleanup                                     *startupInventory
	PrivateClusterValidatedAt, ToolCallsValidatedAt                                    string
	Invocations                                                                        []invocationEvidence
	DesktopLaunchPID                                                                   int
	DesktopLaunchedAt                                                                  string
	RunID, Root, StartedAt, ReadyAt, ShutdownObservedAt, ClusterSHA256, ManifestSHA256 string
	HostMemoryBytes, HostCPUs, DiskAvailableBytes                                      int64
	ReclaimableMemoryPercent                                                           int
	Desktop, ControlVM                                                                 native.ProcessIdentity
	PhysicalAbsent                                                                     bool
	Error                                                                              string
	DesktopExitError, ShutdownError                                                    string
	HostProbeAt, HostProbeAddress, HostProbeResult                                     string
}

type nativeHarness struct {
	profile                  nativeStorageProfile
	storageAvailable         func() (int64, error)
	root, support, resources string
	cmd                      *exec.Cmd
	done                     chan error
	output                   *boundedOutput
	report                   runReport
	process                  processOperations
	record                   func() error
}

type boundedOutput struct {
	diagnostic *diagnosticWriter
	closed     bool
	mu         sync.Mutex
	file       *os.File
	left       int
	tail       string
	ready      chan struct{}
	once       sync.Once
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	w.tail += string(p)
	if strings.Contains(w.tail, "desktop acceptance ready") {
		w.once.Do(func() { close(w.ready) })
	}
	if len(w.tail) > 1024 {
		w.tail = w.tail[len(w.tail)-1024:]
	}
	if w.closed {
		return n, nil
	}
	if w.diagnostic == nil {
		w.diagnostic = newDiagnosticWriter(w.file, w.left)
	}
	return w.diagnostic.Write(p)
}
func (w *boundedOutput) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	var err error
	if w.diagnostic != nil {
		err = w.diagnostic.Close()
	}
	return errors.Join(err, w.file.Close())
}

func (h *nativeHarness) persist() error {
	data, err := json.MarshalIndent(h.report, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(h.root, "run.json.tmp"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(h.root, "run.json")); err != nil {
		return err
	}
	d, err := os.Open(h.root)
	if err != nil {
		return err
	}
	err = d.Sync()
	closeErr := d.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	page, err := os.OpenFile(filepath.Join(h.root, "run.html"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	rendered := template.Must(template.New("report").Parse(`<html><body><h1>Native Desktop acceptance</h1><pre>{{.}}</pre></body></html>`)).Execute(page, string(data))
	closeErr = page.Close()
	if rendered != nil {
		return rendered
	}
	return closeErr
}
func nativeDesktopArgs(support, resources string) []string {
	return []string{"desktop", "--acceptance-headless", "--without-graphiti", "--execution-vm", "--support-dir", support, "--resources-dir", resources}
}

func startDesktop(t *testing.T, profile nativeStorageProfile) *nativeHarness {
	t.Helper()
	require.NoError(t, native.AcceptanceSupported())
	_, profileErr := nativeDiskBudget(profile, 1, 1)
	require.NoError(t, profileErr)
	binary, prepared, execution := os.Getenv("OAP_DESKTOP_ACCEPTANCE_BIN"), os.Getenv("OAP_DESKTOP_ACCEPTANCE_CONTROL"), os.Getenv("OAP_DESKTOP_ACCEPTANCE_EXECUTION")
	require.NotEmpty(t, binary, "explicit signed Desktop binary required")
	require.NotEmpty(t, prepared, "explicit trusted control image required")
	require.NotEmpty(t, execution, "explicit trusted execution bundle required")
	require.NoError(t, exec.Command("/usr/bin/codesign", "--verify", "--strict", binary).Run())
	var hostMemory, hostCPUs int64
	for _, key := range []string{"hw.memsize", "hw.ncpu"} {
		b, err := exec.Command("/usr/sbin/sysctl", "-n", key).Output()
		require.NoError(t, err)
		value, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		require.NoError(t, err)
		if key == "hw.memsize" {
			hostMemory = value
			require.GreaterOrEqual(t, value, int64(16<<30))
		} else {
			hostCPUs = value
			require.GreaterOrEqual(t, value, int64(6))
		}
	}
	pressure, err := exec.Command("/usr/bin/memory_pressure").Output()
	require.NoError(t, err)
	marker := "System-wide memory free percentage: "
	i := strings.LastIndex(string(pressure), marker)
	require.NotEqual(t, -1, i)
	percent, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(string(pressure)[i+len(marker):]), "%")))
	require.NoError(t, err)
	require.GreaterOrEqual(t, percent, 20, "insufficient reclaimable host memory for private cluster+experiment")
	root, err := os.MkdirTemp("/private/tmp", "oap-native-acceptance-")
	require.NoError(t, err)
	h := &nativeHarness{root: root, support: filepath.Join(root, "support"), resources: filepath.Join(root, "resources"), done: make(chan error, 1), profile: profile, storageAvailable: hostAvailableBytes}
	h.process = processOperations{observe: native.AcceptanceObserveProcess, signal: native.AcceptanceSignalProcess, absent: native.AcceptanceProcessAbsent}
	h.record = h.persist
	h.report = runReport{RunID: filepath.Base(root), Root: root, StartedAt: time.Now().UTC().Format(time.RFC3339Nano), HostMemoryBytes: hostMemory, HostCPUs: hostCPUs, ReclaimableMemoryPercent: percent, StorageProfile: profile}
	// Registered before staging and launch, and runs after owned process cleanup.
	// Startup failures leave unobserved staging/readiness phases nil.
	t.Cleanup(func() {
		if t.Failed() && h.report.Error == "" {
			h.report.Error = "native acceptance failed; see bounded test output"
		}
		h.finishStorage(t)
	})
	require.NoError(t, h.report.StorageSamples.capture(storageBeforeStage, h.storageAvailable))
	available := *h.report.StorageSamples.BeforeStage.AvailableBytes
	h.report.DiskAvailableBytes = available // Keep the original whole-volume observation.
	require.NoError(t, h.persist())
	t.Logf("retained native acceptance evidence: %s", root)
	// Deliberately no TempDir/RemoveAll: uncertain ownership evidence survives.
	for _, dir := range []string{h.support, h.resources, filepath.Join(h.resources, "execution")} {
		require.NoError(t, os.Mkdir(dir, 0700))
	}
	openSource := func(path string) *os.File {
		f, err := os.Open(path)
		require.NoError(t, err)
		return f
	}
	control := openSource(filepath.Join(prepared, "rootfs.img"))
	defer func() { require.NoError(t, control.Close()) }()
	experiment := openSource(filepath.Join(execution, "execution.raw"))
	defer func() { require.NoError(t, experiment.Close()) }()
	manifest := openSource(filepath.Join(execution, "execution.manifest.json"))
	defer func() { require.NoError(t, manifest.Close()) }()
	controlBytes, err := preparedSourceSize(control)
	require.NoError(t, err)
	experimentBytes, err := preparedSourceSize(experiment)
	require.NoError(t, err)
	data, err := io.ReadAll(io.NewSectionReader(manifest, 0, (64<<10)+1))
	require.NoError(t, err)
	catalog, err := host.ParsePreparedCatalog(data)
	require.NoError(t, err)
	manifestHash := sha256.Sum256(data)
	h.report.ManifestSHA256 = hex.EncodeToString(manifestHash[:])
	require.Equal(t, catalog.DiskBytes, experimentBytes, "prepared experiment logical capacity")
	h.report.ControlLogicalImageBytes = controlBytes
	h.report.ExperimentLogicalImageBytes = experimentBytes
	h.report.RequiredDiskBudgetBytes, err = nativeDiskBudget(profile, controlBytes, experimentBytes)
	require.NoError(t, err)
	require.NoError(t, h.persist())
	require.GreaterOrEqual(t, available, h.report.RequiredDiskBudgetBytes, "insufficient free space for selected native storage profile")
	var cluster struct {
		SHA256 string `json:"sha256"`
	}
	data, err = os.ReadFile(filepath.Join(prepared, "cluster.manifest.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &cluster))
	require.NoError(t, stagePreparedResource(control, filepath.Join(h.resources, "rootfs.img"), controlBytes, cluster.SHA256, 0600))
	h.report.ClusterSHA256 = cluster.SHA256
	require.NoError(t, stagePreparedResource(experiment, filepath.Join(h.resources, "execution", "execution.raw"), experimentBytes, catalog.SHA256, 0600))
	require.NoError(t, stagePreparedResource(manifest, filepath.Join(h.resources, "execution", "execution.manifest.json"), 64<<10, h.report.ManifestSHA256, 0600))
	for _, item := range []struct {
		source, destination, digest string
		mode                        os.FileMode
	}{
		{filepath.Join(prepared, "ap-vm-key"), filepath.Join(h.resources, "ap-vm-key"), "", 0600},
		{filepath.Join(execution, "apvmworker"), filepath.Join(h.resources, "execution", "apvmworker"), catalog.WorkerSHA256, 0700},
	} {
		func() {
			source := openSource(item.source)
			defer func() { require.NoError(t, source.Close()) }()
			size, err := preparedSourceSize(source)
			require.NoError(t, err)
			digest := item.digest
			if digest == "" {
				sum := sha256.New()
				_, err := io.Copy(sum, io.NewSectionReader(source, 0, size+1))
				require.NoError(t, err)
				digest = hex.EncodeToString(sum.Sum(nil))
			}
			require.NoError(t, stagePreparedResource(source, item.destination, size, digest, item.mode))
		}()
	}
	require.NoError(t, h.report.StorageSamples.capture(storageAfterStage, h.storageAvailable))
	require.NoError(t, h.persist())
	config := []byte(`{"model":{"provider":"openai","apiKey":"synthetic-unused-acceptance-key","name":"synthetic-no-model-turn"},"healthNotifications":false}`)
	require.NoError(t, os.WriteFile(filepath.Join(h.support, "config.json"), config, 0600))
	require.NoError(t, h.persist())
	log, err := os.OpenFile(filepath.Join(root, "desktop-output.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	h.output = &boundedOutput{file: log, left: 512 << 10, ready: make(chan struct{})}
	h.cmd = exec.Command(binary, nativeDesktopArgs(h.support, h.resources)...)
	// Do not inherit cloud/model tokens, kubeconfig, proxies or user app configuration.
	h.cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + os.Getenv("HOME"), "TMPDIR=" + root}
	h.cmd.Stdout = h.output
	h.cmd.Stderr = h.output
	require.NoError(t, h.cmd.Start())
	require.NoError(t, h.trackDesktop(t, binary, h.cmd.Process.Pid, h.cmd.Wait))
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	deadline := time.NewTimer(12 * time.Minute)
	defer deadline.Stop()
	waiting := true
	for waiting {
		select {
		case <-h.output.ready:
			waiting = false
		case err := <-h.done:
			h.done <- err
			t.Fatalf("Desktop exited before readiness (%v); evidence retained at %s", err, root)
		case <-deadline.C:
			t.Fatalf("Desktop startup timed out; evidence retained at %s", root)
		case <-ticker.C:
			if h.report.ControlVM.PID != 0 && h.report.HostProbeAt == "" {
				h.probeOwnedGuest(t)
			}
			// Capture physical birth as soon as the disk+EFI pair is visible,
			// independently of SSH, installation, and overall readiness.
			if h.report.ControlVM.PID == 0 {
				ids, observeErr := native.AcceptanceObservePhysical(context.Background(), filepath.Join(h.support, "rootfs.img"), filepath.Join(h.support, "efi", "efivars"))
				if observeErr == nil && len(ids) == 1 {
					h.report.ControlVM = ids[0]
					require.NoError(t, h.persist())
				}
				if observeErr == nil && len(ids) > 1 {
					t.Fatalf("ambiguous owned control domain; retain %s", root)
				}
			}
		}
	}
	h.report.ReadyAt = time.Now().UTC().Format(time.RFC3339Nano)
	require.NoError(t, h.report.StorageSamples.capture(storageReady, h.storageAvailable))
	if h.profile == nativeStorageControlOnly {
		h.report.StartupInventoryReady, err = observeStartupInventory(h.support)
		require.NoError(t, err)
	}
	require.NoError(t, h.persist())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	identities, err := native.AcceptanceObservePhysical(ctx, filepath.Join(h.support, "rootfs.img"), filepath.Join(h.support, "efi", "efivars"))
	require.NoError(t, err)
	require.Len(t, identities, 1, "exact owned persistent control VM must be observed before ToolCalls")
	if h.report.ControlVM.PID != 0 {
		require.Equal(t, h.report.ControlVM, identities[0], "physical identity must never change")
	}
	h.report.ControlVM = identities[0]
	require.NoError(t, h.persist())
	return h
}
func (h *nativeHarness) assertPrivateCluster(t *testing.T) {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", filepath.Join(h.support, "kubeconfig"))
	require.NoError(t, err)
	client, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, nodes.Items, 1)
	ready := false
	for _, condition := range nodes.Items[0].Status.Conditions {
		ready = ready || condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
	}
	require.True(t, ready)
	h.report.PrivateClusterValidatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	require.NoError(t, h.persist())
}
func (h *nativeHarness) shutdown(t lifecycleReporter) {
	t.Helper()
	defer func() {
		if err := h.output.Close(); err != nil {
			t.Error(err)
		}
	}()
	var stopErr, exitErr error
	select {
	case exitErr = <-h.done:
	default:
		if h.report.Desktop.PID == 0 {
			stopErr = fmt.Errorf("Desktop birth unknown after launch pid %d; preserve ownership evidence without signaling", h.report.DesktopLaunchPID)
			break
		}
		stopErr = h.process.signal(h.report.Desktop, syscall.SIGINT)
		if stopErr == nil {
			select {
			case exitErr = <-h.done:
			case <-time.After(90 * time.Second):
				stopErr = fmt.Errorf("owned Desktop did not finish bounded shutdown")
			}
		}
	}
	if exitErr != nil {
		h.report.DesktopExitError = exitErr.Error()
		h.report.Error = exitErr.Error()
		t.Errorf("Desktop exited unsuccessfully; preserve %s: %v", h.root, exitErr)
	}
	if h.report.Desktop.PID == 0 {
		stopErr = errors.Join(stopErr, fmt.Errorf("Desktop birth was never established; absence cannot be confirmed"))
	} else {
		absent, err := h.process.absent(h.report.Desktop)
		if err != nil || !absent {
			stopErr = errors.Join(stopErr, fmt.Errorf("Desktop absence not confirmed: %v", err))
		}
	}
	if h.report.ControlVM.PID != 0 {
		absent, err := h.process.absent(h.report.ControlVM)
		if err != nil {
			stopErr = errors.Join(stopErr, err)
		} else if !absent {
			stopErr = errors.Join(stopErr, fmt.Errorf("owned physical control VM still present after Desktop shutdown"))
		} else {
			h.report.PhysicalAbsent = true
		}
	}
	if h.report.ControlVM.PID == 0 {
		stopErr = errors.Join(stopErr, fmt.Errorf("physical control birth was never captured; preserve ownership evidence"))
	}
	if stopErr != nil {
		h.report.ShutdownError = stopErr.Error()
		t.Errorf("native shutdown uncertain; preserve %s: %v", h.root, stopErr)
	}
	h.report.ShutdownObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := h.record(); err != nil {
		t.Error(err)
	}
}

func (h *nativeHarness) probeOwnedGuest(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.support, "efi", "console.log"))
	if err != nil {
		return
	}
	if len(data) > 64<<10 {
		data = data[len(data)-(64<<10):]
	}
	mac, err := os.ReadFile(filepath.Join(h.support, "cluster-mac"))
	if err != nil {
		t.Error(err)
		return
	}
	matches := regexp.MustCompile(`ACCEPTANCE_NETWORK=([0-9a-f:]+),([0-9.]+)`).FindAllSubmatch(data, -1)
	for _, match := range matches {
		if string(match[1]) != strings.TrimSpace(string(mac)) {
			continue
		}
		ip := net.ParseIP(string(match[2]))
		if ip == nil || !ip.IsPrivate() {
			t.Error("invalid owned diagnostic address")
			return
		}
		absent, err := native.AcceptanceProcessAbsent(h.report.ControlVM)
		if err != nil || absent {
			return
		}
		h.report.HostProbeAt = time.Now().UTC().Format(time.RFC3339Nano)
		h.report.HostProbeAddress = net.JoinHostPort(ip.String(), "22")
		conn, err := net.DialTimeout("tcp", h.report.HostProbeAddress, 2*time.Second)
		if err != nil {
			h.report.HostProbeResult = err.Error()
		} else {
			h.report.HostProbeResult = "TCP connected"
			if err = conn.Close(); err != nil {
				h.report.HostProbeResult = err.Error()
			}
		}
		require.NoError(t, h.persist())
		return
	}
}

// All arithmetic is checked before converting the whole-volume observation.
func hostAvailableBytes() (int64, error) {
	var disk syscall.Statfs_t
	if err := syscall.Statfs("/private/tmp", &disk); err != nil {
		return 0, err
	}
	if disk.Bsize <= 0 || uint64(disk.Bavail) > uint64(math.MaxInt64)/uint64(disk.Bsize) {
		return 0, fmt.Errorf("invalid or overflowing host available bytes")
	}
	return int64(disk.Bavail) * int64(disk.Bsize), nil
}
func (h *nativeHarness) finishStorage(t lifecycleReporter) {
	if h.profile == nativeStorageControlOnly {
		var err error
		h.report.StartupInventoryCleanup, err = observeStartupInventory(h.support)
		if err != nil {
			t.Error(err)
		}
	}
	if err := h.report.StorageSamples.capture(storageCleanup, h.storageAvailable); err != nil {
		t.Error(err)
	}
	if err := h.record(); err != nil {
		t.Error(err)
	}
}
func preparedSourceSize(source *os.File) (int64, error) {
	st, err := source.Stat()
	if err != nil {
		return 0, err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() == math.MaxInt64 {
		return 0, fmt.Errorf("invalid prepared resource")
	}
	return st.Size(), nil
}

// The caller keeps its pristine source FD open and supplies its original ceiling.
// RequireClone never silently converts native staging into full-image allocation.
func stagePreparedResource(source *os.File, destination string, maxBytes int64, expectedSHA string, mode os.FileMode) (err error) {
	size, err := preparedSourceSize(source)
	if err != nil {
		return err
	}
	if maxBytes <= 0 || maxBytes == math.MaxInt64 || size > maxBytes {
		return fmt.Errorf("prepared resource exceeds source ceiling")
	}
	output, _, err := diskimage.Create(source, destination, maxBytes, diskimage.RequireClone)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, output.Close()) }()
	if err = output.Chmod(mode); err != nil {
		return err
	}
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(output, size+1))
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(sum.Sum(nil)) != expectedSHA {
		return fmt.Errorf("staged prepared resource size or hash mismatch")
	}
	return output.Sync()
}
