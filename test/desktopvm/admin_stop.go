//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"io"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/intstr"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const adminStopCommand = `set -eu
 IFS= read -r nonce
 test "${#nonce}" -eq 64
 case "$nonce" in *[!0-9a-f]*) exit 64;; esac
 test -c /dev/hvc0 && test -w /dev/hvc0
 trap '' TERM INT HUP
 i=0; while test "$i" -lt 10000; do i=$((i+1)); done
 printf '\nAP_ACCEPTANCE_LOOP:%s\n' "$nonce" > /dev/hvc0
 while :; do i=$(((i+1)%10000)); done
`

type adminStopEvidence struct {
	PreActionHost                              *adminStopHostObservation `json:",omitempty"`
	PreparedAt, CLIStartedAt, ActionFinishedAt string
	CLILaunched                                bool
	ActionError                                string
	ActionElapsedNs                            int64
	ExclusiveActionCauseProven                 bool
	ActionCausalityLimitation                  string
	requestedAt                                time.Time // retains monotonic clock; never serialized

	MarkerSHA256, MarkerObservedAt                                   string
	MarkerBytes                                                      int
	BirthsCaptured                                                   bool
	Trigger, RequestedAt, PhysicalAbsentAt, CLIReturnedAt            string
	PhysicalAbsentElapsedNs, CLIReturnedElapsedNs, CleanupElapsedNs  int64
	CLICompleted                                                     bool
	CLIError                                                         string
	Disabled, OriginalRevoked, NoNewDomain, ControlAlive, APIHealthy bool
	RefusalName, RefusalUID, RefusalKind                             string
	ExplicitHostAdmissionRejection                                   bool
	RelayPolicyRetained                                              bool
	ControllerCleanupObserved                                        bool
	OriginalFinalizerReleased                                        bool
	RefusalFinalizerPresent                                          bool
	RefusalCleanupState                                              string
	HostRevokedAt, ControllerRevokedAt                               string
	OriginalGeneration                                               uint64
	RefusalObservation                                               invocationAPIObservation
}

func newAdminStopFixture(image, manifest string) invocationFixture {
	f := newInvocationFixture(image, manifest)
	sub := f.toolkit.Spec.Subcommands[0]
	sub.Path = []string{"admin-stop"}
	f.toolkit.Spec.Subcommands = []api.ToolkitSubcommand{sub}
	f.toolspec.Spec.AllowSubcommands = []string{"admin-stop"}
	f.class.Spec.Tools[0].Command[2] = adminStopCommand
	return f
}
func newAdminStopCall(f invocationFixture, o metav1.OwnerReference, i int, nonce string) *api.ToolCall {
	c := newInvocationCall(f, o, i, "admin-stop", "")
	c.Spec.Mode = api.ToolCallModeSync
	c.Spec.Stdin = nonce + "\n"
	c.Spec.InputArtifacts = nil
	c.Spec.CaptureOutputs = nil
	c.Spec.Timeout.Duration = 480 * time.Second
	return c
}

// Open each component relative to a pinned directory FD, refusing symlinks at
// every level. No arbitrary console path is accepted from API or guest output.
func openPrivateRegular(path string, max int64) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("noncanonical private evidence path")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, e := unix.Openat(fd, part, flags, 0)
		ce := unix.Close(fd)
		if e != nil {
			return nil, errors.Join(e, ce)
		}
		if ce != nil {
			return nil, errors.Join(ce, unix.Close(next))
		}
		if i >= len(parts)-3 && i < len(parts)-1 {
			var st unix.Stat_t
			if err := unix.Fstat(next, &st); err != nil {
				return nil, errors.Join(err, unix.Close(next))
			}
			if int(st.Uid) != os.Getuid() || st.Mode&0777 != 0700 {
				return nil, errors.Join(fmt.Errorf("nonprivate owned evidence directory"), unix.Close(next))
			}
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err == nil && (!st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > max) {
		err = fmt.Errorf("unsafe private evidence file")
	}
	var stat unix.Stat_t
	if err == nil {
		err = unix.Fstat(fd, &stat)
		if err == nil && int(stat.Uid) != os.Getuid() {
			err = fmt.Errorf("foreign evidence owner")
		}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func readAdminStopMarker(support, dir, nonce string) (matched bool, n int, err error) {
	if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(nonce) || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(filepath.Base(dir)) || filepath.Dir(dir) != filepath.Join(support, "execution-journal-guests") {
		return false, 0, fmt.Errorf("invalid owned console scope")
	}
	f, err := openPrivateRegular(filepath.Join(dir, "console.log"), 64<<10)
	if err != nil {
		return false, 0, err
	}
	data, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	err = errors.Join(err, f.Close())
	if err != nil {
		return false, 0, err
	}
	n = len(data)
	if n > 64<<10 {
		return false, 64 << 10, fmt.Errorf("console cap exceeded")
	}
	marker := []byte("AP_ACCEPTANCE_LOOP:" + nonce)
	count := 0
	// Only complete exact lines count; partial tail is retried by the caller.
	lines := bytes.Split(data, []byte{'\n'})
	for _, line := range lines[:len(lines)-1] {
		if bytes.Equal(bytes.TrimSuffix(line, []byte{'\r'}), marker) {
			count++
		}
	}
	if count > 1 {
		return false, n, fmt.Errorf("duplicate console marker")
	}
	if count == 1 {
		return true, n, nil
	}
	if n == 64<<10 {
		return false, n, fmt.Errorf("console exhausted before marker")
	}
	return false, n, nil
}

type adminStopCommandResult struct {
	finishedAt time.Time
	err        error
}

type adminStopOperations struct {
	now        func() time.Time
	pause      func(context.Context) error
	revalidate func(context.Context) error
	// start invokes the boundary callback immediately before cmd.Start, after
	// constructing the fixed command, and returns a wait closure only on success.
	start  func(context.Context, func() error) (func() adminStopCommandResult, error)
	absent func() (bool, error)
}

// Preparation persistence precedes the synchronous launch boundary. The worker
// returns the actual completion sample; all report writes stay on this goroutine.
func performAdminStop(ctx context.Context, e *adminStopEvidence, ops adminStopOperations, persist func() error) (resultErr error) {
	if !e.BirthsCaptured || e.MarkerObservedAt == "" || e.PreparedAt != "" || e.RequestedAt != "" {
		return fmt.Errorf("admin stop prerequisites missing or trigger repeated")
	}
	e.Trigger = "LocalAdminStop"
	e.PreparedAt = ops.now().UTC().Format(time.RFC3339Nano)
	e.ActionCausalityLimitation = "No action correlation ID: chronology does not exclude a coincident post-launch lease or controller stop"
	actionCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	var done chan adminStopCommandResult
	joined := false
	apply := func(result adminStopCommandResult) error {
		e.CLIReturnedAt = result.finishedAt.UTC().Format(time.RFC3339Nano)
		e.CLIReturnedElapsedNs = result.finishedAt.Sub(e.requestedAt).Nanoseconds()
		e.CLICompleted = result.err == nil
		if result.err != nil {
			e.CLIError = invocationDiagnostic(result.err.Error(), 1024)
		}
		if result.finishedAt.IsZero() || result.finishedAt.Before(e.requestedAt) {
			return errors.Join(result.err, fmt.Errorf("invalid CLI completion chronology"))
		}
		return result.err
	}
	defer func() {
		cancel()
		if done != nil && !joined {
			resultErr = errors.Join(resultErr, apply(<-done))
		}
		finished := ops.now()
		e.ActionFinishedAt = finished.UTC().Format(time.RFC3339Nano)
		if !e.requestedAt.IsZero() {
			e.ActionElapsedNs = finished.Sub(e.requestedAt).Nanoseconds()
		}
		if resultErr != nil {
			e.ActionError = invocationDiagnostic(resultErr.Error(), 1024)
		}
		// Preserve the action error even if the final evidence write also fails.
		resultErr = errors.Join(resultErr, persist())
	}()
	if err := persist(); err != nil {
		return err
	}
	boundary := func() error {
		if !e.requestedAt.IsZero() {
			return fmt.Errorf("stop launch boundary repeated")
		}
		if err := ops.revalidate(actionCtx); err != nil {
			return err
		}
		gone, err := ops.absent()
		if err != nil {
			return err
		}
		if gone {
			return fmt.Errorf("physical process absent before stop launch")
		}
		if err := actionCtx.Err(); err != nil {
			return err
		}
		// No persistence, goroutine scheduling or API read between this sample and
		// the fixed command's Start call. This is a local-host chronology boundary,
		// not a unique attribution token or a cross-machine clock comparison.
		e.requestedAt = ops.now()
		e.RequestedAt = e.requestedAt.UTC().Format(time.RFC3339Nano)
		return nil
	}
	wait, err := ops.start(actionCtx, boundary)
	if err != nil {
		return err
	}
	if wait == nil || e.requestedAt.IsZero() {
		return fmt.Errorf("CLI launch boundary not established")
	}
	e.CLILaunched = true
	e.CLIStartedAt = ops.now().UTC().Format(time.RFC3339Nano)
	done = make(chan adminStopCommandResult, 1)
	go func() { done <- wait() }()
	if err := persist(); err != nil {
		return err
	}
	for {
		gone, err := ops.absent()
		if err != nil {
			return err
		}
		observed := ops.now()
		elapsed := observed.Sub(e.requestedAt)
		if elapsed < 0 || elapsed > 15*time.Second {
			return fmt.Errorf("physical termination exceeded 15s or invalid monotonic chronology")
		}
		if gone {
			e.PhysicalAbsentAt = observed.UTC().Format(time.RFC3339Nano)
			e.PhysicalAbsentElapsedNs = elapsed.Nanoseconds()
			if err := persist(); err != nil {
				return err
			}
			break
		}
		if err := ops.pause(actionCtx); err != nil {
			return err
		}
	}
	select {
	case result := <-done:
		joined = true
		return apply(result)
	case <-actionCtx.Done():
		return actionCtx.Err()
	}
}

func validateAdminStopLaunch(original, observed host.Record, tc *api.ToolCall) error {
	if observed.Scope != original.Scope || observed.Ownership != original.Ownership {
		return fmt.Errorf("invocation rebound before stop launch")
	}
	st := observed.State
	if st.Phase != host.Ready || st.Revoked || !st.RevokedAt.IsZero() || !st.TerminatedAt.IsZero() || !st.CleanedAt.IsZero() || st.Error != "" || st.ObservationFailed || st.Generation != original.State.Generation {
		return fmt.Errorf("host already stopped or uncertain before selected action")
	}
	if tc.Status.Execution == nil || tc.Status.Execution.StopRequestedAt != nil || tc.Status.FinishedAt != nil {
		return fmt.Errorf("controller already stopping before selected action")
	}
	for _, kind := range []string{api.ToolCallConditionFailed, api.ToolCallConditionTimeout, api.ToolCallConditionSucceeded, api.ToolCallConditionCanceled} {
		if apimeta.IsStatusConditionTrue(tc.Status.Conditions, kind) {
			return fmt.Errorf("controller terminal before selected action")
		}
	}
	return nil
}

func validateAdminStopChronology(start time.Time, original, observed host.Record) error {
	st := observed.State
	if start.IsZero() || st.Generation <= original.State.Generation || !st.Revoked || st.Phase != host.Gone || st.Error != "" || st.ObservationFailed || st.RevokedAt.IsZero() || st.TerminatedAt.IsZero() || st.CleanedAt.IsZero() {
		return fmt.Errorf("incomplete stopped host evidence")
	}
	// Host journal and the action timestamp use this Mac's wall clock. This
	// conservative attribution check never replaces the monotonic15s bound.
	if st.RevokedAt.Before(start) || st.TerminatedAt.Before(start) || st.TerminatedAt.Before(st.RevokedAt) || st.CleanedAt.Before(st.TerminatedAt) {
		return fmt.Errorf("revocation or termination predates action or has ambiguous host chronology")
	}
	return nil
}

// This completion shape is only one component of stop proof. Callers also
// require the guarded local action, same-host chronology and physical cleanup.
func validateAdminStopTerminal(tc *api.ToolCall, attempt, bindingRef, endpoint string) error {
	if err := validateAdminStopEndpoint(endpoint); err != nil {
		return err
	}
	e := tc.Status.Execution
	if tc.Spec.Mode != api.ToolCallModeSync || e == nil || attempt == "" || bindingRef == "" || e.AttemptID != attempt || e.SandboxKind != "desktop-vm" || e.Sandbox == nil || e.Sandbox.Kind != "desktop-vm" || e.Sandbox.Prewarmed || e.Sandbox.Ref != bindingRef || e.DispatchState != "completed" {
		return fmt.Errorf("stopped call lacks matching completed synchronous native binding")
	}
	// FinishedAt is the control VM clock, NOT the host action clock.
	if tc.Status.ExitCode == nil || *tc.Status.ExitCode != -1 || tc.Status.FinishedAt == nil || tc.Status.FinishedAt.IsZero() {
		return fmt.Errorf("stopped call lacks indeterminate exit and finish observation")
	}
	if !apimeta.IsStatusConditionTrue(tc.Status.Conditions, api.ToolCallConditionValidated) {
		return fmt.Errorf("stopped call not validated")
	}
	running := apimeta.FindStatusCondition(tc.Status.Conditions, api.ToolCallConditionRunning)
	if running == nil || running.Status != metav1.ConditionFalse || running.Reason != api.ReasonExecClosed {
		return fmt.Errorf("stopped call execution not closed")
	}

	for _, kind := range []string{api.ToolCallConditionTimeout, api.ToolCallConditionSucceeded, api.ToolCallConditionCanceled} {
		if apimeta.IsStatusConditionTrue(tc.Status.Conditions, kind) {
			return fmt.Errorf("unexpected admin stop terminal outcome")
		}
	}
	c := apimeta.FindStatusCondition(tc.Status.Conditions, api.ToolCallConditionFailed)
	if c == nil || c.Status != metav1.ConditionTrue || (c.Reason != api.ReasonNonZeroExit || (c.Message != "dispatch may already have executed; outcome indeterminate\nDesktop bridge: execution disabled by local stop" && c.Message != "dispatch may already have executed; outcome indeterminate\n"+fmt.Sprintf("Post %q: Desktop bridge: execution disabled by local stop", endpoint+"/exec"))) {
		return fmt.Errorf("expected selected-stop terminal failure")
	}
	return nil
}

// Require the authenticated broker's exact unknown-recovery denial. A blocked
// path, cancellation or transport failure cannot prove stopped-host admission.
func validateAdminStopRefusal(tc *api.ToolCall, endpoint string) error {
	if err := validateAdminStopEndpoint(endpoint); err != nil {
		return err
	}
	e := tc.Status.Execution
	if !apimeta.IsStatusConditionTrue(tc.Status.Conditions, api.ToolCallConditionValidated) || e == nil || e.SandboxKind != "desktop-vm" || e.AttemptID == "" || e.Sandbox != nil || e.DispatchState != "pending" {
		return fmt.Errorf("refusal lacks validated native intent without binding")
	}
	c := apimeta.FindStatusCondition(tc.Status.Conditions, api.ToolCallConditionFailed)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != api.ReasonSandboxUnresolved || c.Message != "Desktop bridge: unknown recovery denied by local stop" {
		return fmt.Errorf("refusal lacks explicit stopped-host unknown-recovery rejection")
	}
	return nil
}

func validateAdminStopEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "5053" {
		return fmt.Errorf("invalid trusted relay endpoint")
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.Is4() || !ip.IsPrivate() || endpoint != "https://"+ip.String()+":5053" {
		return fmt.Errorf("invalid private relay endpoint")
	}
	return nil
}

// API metav1.Time persistence has whole-second precision. Compare with the
// retained host timestamps at that precision; do not compare control wall clocks
// with the Mac action clock or synthesize confirmation from pointer presence.
func validateAdminStopControllerCleanup(tc *api.ToolCall, r host.Record) error {
	e := tc.Status.Execution
	if e == nil || e.RevocationState != "acknowledged" || e.CleanupState != "complete" {
		return fmt.Errorf("controller cleanup not acknowledged and complete")
	}
	for _, proof := range []struct {
		kind  string
		stamp *metav1.Time
		host  time.Time
	}{
		{api.ToolCallConditionExecutionRevoked, e.RevokedAt, r.State.RevokedAt},
		{api.ToolCallConditionExecutionTerminated, e.TerminatedAt, r.State.TerminatedAt},
		{api.ToolCallConditionExecutionCleanupComplete, e.CleanupCompletedAt, r.State.CleanedAt},
	} {
		c := apimeta.FindStatusCondition(tc.Status.Conditions, proof.kind)
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != "HostConfirmed" || proof.stamp == nil || proof.stamp.IsZero() || proof.host.IsZero() || !proof.stamp.Time.Equal(proof.host.Truncate(time.Second)) {
			return fmt.Errorf("controller lacks matching host-confirmed %s", proof.kind)
		}
	}
	if e.TerminatedAt.Before(e.RevokedAt) || e.CleanupCompletedAt.Before(e.TerminatedAt) {
		return fmt.Errorf("controller cleanup timestamp order invalid")
	}
	return nil
}

// Compare the retained owned policy with the exact operator-only security shape,
// not merely with a possibly broadened baseline. Resource versions may advance.
func validateAdminStopRelay(original, current networkingv1.NetworkPolicy, a api.SandboxExecutionAuthority, endpoint string) error {
	if err := validateAdminStopEndpoint(endpoint); err != nil {
		return err
	}
	u, _ := url.Parse(endpoint)
	tcp, port := corev1.ProtocolTCP, intstr.FromInt32(5053)
	expected := networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "spicebox-operator"}}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: u.Hostname() + "/32"}}}, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}}}}}
	owners := []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "SandboxExecutionAuthority", Name: a.Name, UID: a.UID}}
	for _, p := range []networkingv1.NetworkPolicy{original, current} {
		if a.UID == "" || a.Spec.InstallationID == "" || p.UID == "" || p.Namespace != a.Namespace || p.Name != a.Name+"-relay" || !p.DeletionTimestamp.IsZero() || p.Annotations["oap.authzed.com/desktop-execution-installation"] != a.Spec.InstallationID || !regexp.MustCompile(`^[A-Za-z0-9-]{20,128}$`).MatchString(p.Annotations["oap.authzed.com/desktop-execution-policy-create"]) || !reflect.DeepEqual(p.OwnerReferences, owners) || !reflect.DeepEqual(p.Spec, expected) {
			return fmt.Errorf("retained relay ownership or security shape invalid")
		}
	}
	if current.UID != original.UID || current.Annotations["oap.authzed.com/desktop-execution-policy-create"] != original.Annotations["oap.authzed.com/desktop-execution-policy-create"] {
		return fmt.Errorf("retained relay replaced")
	}
	return nil
}

func readAdminStopDisabled(support, installation string) error {
	f, err := openPrivateRegular(filepath.Join(support, "execution-trust", "trust.json"), 64<<10)
	if err != nil {
		return err
	}
	// Decode only allowlisted values; no signing seed or transport content is
	// retained in evidence or formatted on a decode error.
	var state struct {
		Disabled            bool
		Installation, Phase string
	}
	dec := json.NewDecoder(io.LimitReader(f, 64<<10))
	err = dec.Decode(&state)
	if err == nil {
		var extra any
		if dec.Decode(&extra) != io.EOF {
			err = fmt.Errorf("trailing trust data")
		}
	}
	closeErr := f.Close()
	if err != nil {
		return errors.Join(fmt.Errorf("invalid bounded trust JSON"), closeErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if !state.Disabled || state.Installation != installation || state.Phase != "ready" {
		return fmt.Errorf("owned durable disable not proven")
	}
	return nil
}

func checkAdminStopInventory(support string, handle host.Handle) error {
	entries, err := os.ReadDir(filepath.Join(support, "execution-journal"))
	if err != nil {
		return err
	}
	count := 0
	for _, entry := range entries {
		if entry.Name() == "lock" {
			continue
		}
		if entry.Name() != string(handle)+".json" || !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected journal entry after local stop")
		}
		count++
	}
	if count != 1 {
		return fmt.Errorf("original journal not retained")
	}
	entries, err = os.ReadDir(filepath.Join(support, "execution-journal-guests"))
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("unexpected native domain after local stop")
	}
	return nil
}
