//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (h *nativeHarness) invocationAPI(t *testing.T) client.Client {
	t.Helper()
	c, err := h.newInvocationAPI()
	require.NoError(t, err)
	return c
}

func (h *nativeHarness) newInvocationAPI() (client.Client, error) {
	if err := h.profile.requireToolCalls(); err != nil {
		return nil, err
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", filepath.Join(h.support, "kubeconfig"))
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 10 * time.Second
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme, networkingv1.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

func checkParkedOwner(ctx context.Context, c client.Client, owner *api.AgentSession) error {
	var class api.AgentClass
	if err := c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Spec.Class}, &class); !apierrors.IsNotFound(err) {
		return fmt.Errorf("parked owner class must remain absent")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
		return err
	}
	if owner.Status.RunnerPodName != "" {
		return fmt.Errorf("unexpected runner creation")
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(owner.Namespace)); err != nil {
		return err
	}
	if len(pods.Items) > 0 {
		return fmt.Errorf("unexpected pod in isolated fixture namespace")
	}

	return nil
}

func (h *nativeHarness) runInvocationFixture(t *testing.T) {
	h.runInvocationCases(t, invocationSmoke)
}

func (h *nativeHarness) runInvocationCases(t *testing.T, scenario invocationScenario) {
	t.Helper()
	require.NoError(t, h.profile.requireToolCalls())
	require.True(t, scenario == invocationSmoke || scenario == invocationOfflineKind || scenario == invocationAdminStop, "unknown invocation scenario")
	c := h.invocationAPI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	data, err := os.ReadFile(filepath.Join(h.resources, "execution", "execution.manifest.json"))
	require.NoError(t, err)
	catalog, err := host.ParsePreparedCatalog(data)
	require.NoError(t, err)
	var authority api.SandboxExecutionAuthority
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		var authorities api.SandboxExecutionAuthorityList
		if err := c.List(ctx, &authorities, client.InNamespace("agentprimitives-system")); err != nil {
			return false, err
		}
		if len(authorities.Items) != 1 {
			return false, fmt.Errorf("expected one isolated execution authority")
		}
		authority = authorities.Items[0]
		var deployment appsv1.Deployment
		if err := c.Get(ctx, client.ObjectKey{Namespace: "agentprimitives-system", Name: "spicebox-operator"}, &deployment); err != nil {
			return false, err
		}
		if err := validateAuthorityWiring(authority, deployment); err != nil {
			return false, err
		}
		return authority.Status.Enabled && deployment.Status.ObservedGeneration >= deployment.Generation && deployment.Status.UpdatedReplicas == 1 && deployment.Status.ReadyReplicas == 1, nil
	}))
	f := newInvocationFixture("sha256:"+catalog.SHA256, h.report.ManifestSHA256)
	verbs := []string{"seed", "report", "report"}
	var images []offlineKindImage
	if scenario == invocationOfflineKind {
		f = newOfflineKindFixture("sha256:"+catalog.SHA256, h.report.ManifestSHA256)
		verbs = []string{"offline-kind"}
		for _, image := range catalog.OfflineImages {
			images = append(images, offlineKindImage{Role: image.Role, Alias: image.Alias, ImageID: image.ImageID})
		}
	}
	if scenario == invocationAdminStop {
		f = newAdminStopFixture("sha256:"+catalog.SHA256, h.report.ManifestSHA256)
	}
	var absent api.AgentClass
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: "default", Name: f.owner.Spec.Class}, &absent)), "no pre-existing runnable owner class")
	for _, o := range []client.Object{f.toolkit, f.toolspec, f.class, f.owner} {
		require.NoError(t, c.Create(ctx, o))
	}
	ownerRef := metav1.OwnerReference{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: f.owner.Name, UID: f.owner.UID}
	f.session.OwnerReferences = []metav1.OwnerReference{ownerRef}
	require.NoError(t, c.Create(ctx, f.session))
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := checkParkedOwner(ctx, c, f.owner); err != nil {
			return false, err
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(f.session), f.session); err != nil {
			return false, err
		}
		if f.session.Status.Sandbox != nil {
			return false, fmt.Errorf("invocation bundle acquired a session sandbox")
		}
		cond := apimeta.FindStatusCondition(f.owner.Status.Conditions, api.AgentSessionConditionClassResolved)
		return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == api.ReasonAgentClassMissing && apimeta.IsStatusConditionTrue(f.session.Status.Conditions, api.SpiceboxSessionConditionReady), nil
	}))
	require.NotNil(t, f.session.Status.ResolvedClass)
	require.Equal(t, api.SandboxLifetimeInvocation, f.session.Status.ResolvedClass.ExecutionLifetime)
	require.Equal(t, "desktop-vm", f.session.Status.ResolvedClass.Sandbox.Kind)
	if scenario == invocationAdminStop {
		h.runAdminStopInvocation(t, ctx, c, f, ownerRef, authority)
		require.NoError(t, checkParkedOwner(ctx, c, f.owner))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(f.session), f.session))
		require.Nil(t, f.session.Status.Sandbox)
		h.report.ToolCallsValidatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		require.NoError(t, h.persist())
		return
	}
	inputRef := ""
	seenHandles := map[string]bool{}
	seenPhysical := map[native.ProcessIdentity]bool{}
	for i, verb := range verbs {
		tc := newInvocationCall(f, ownerRef, i, verb, inputRef)
		if scenario == invocationOfflineKind {
			tc = newOfflineKindCall(f, ownerRef)
		}
		require.NoError(t, c.Create(ctx, tc))
		h.report.Invocations = append(h.report.Invocations, invocationEvidence{Name: tc.Name, ToolCallUID: string(tc.UID)})
		evidence := &h.report.Invocations[len(h.report.Invocations)-1]
		require.NoError(t, h.persist())
		require.NoError(t, wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, tc.Spec.Timeout.Duration+30*time.Second, true, func(ctx context.Context) (bool, error) {
			if err := checkParkedOwner(ctx, c, f.owner); err != nil {
				return false, err
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(tc), tc); err != nil {
				return false, err
			}
			if err := observeInvocationStatus(tc, evidence, h.persist); err != nil {
				return false, err
			}
			r, ready, err := pollInvocationRecord(h.support, tc)
			if err != nil || !ready {
				return false, err
			}
			if err := h.captureInvocationBirth(ctx, r, evidence); err != nil {
				return false, err
			}
			if tc.Status.Execution == nil || tc.Status.Execution.CleanupCompletedAt == nil {
				return false, nil
			}
			if err := validateInvocationResult(tc); err != nil {
				return false, err
			}
			return h.observeInvocationCleanup(tc, r, evidence)
		}))
		require.False(t, seenHandles[evidence.Handle], "guest handle reused")
		seenHandles[evidence.Handle] = true
		require.False(t, seenPhysical[evidence.Physical], "physical VM reused")
		seenPhysical[evidence.Physical] = true
		require.Equal(t, authority.Spec.InstallationID, tc.Status.Execution.InstallationID)
		require.Equal(t, authority.UID, tc.Status.Execution.ExecutionAuthorityUID)
		require.Equal(t, f.owner.UID, tc.Status.Execution.OwnerUID)
		output := h.fetchArtifact(t, tc.Status.OutputArtifacts[0].ArtifactRef)
		stdout := h.fetchArtifact(t, tc.Status.StdoutArtifactRef)
		if scenario == invocationOfflineKind {
			evidence.OfflineKind, err = validateOfflineKindOutput(output, stdout, images)
			require.NoError(t, err)
		} else {
			expected := fixtureHTML
			if i == 0 {
				expected = fixtureInput
			}
			require.Equal(t, expected, string(output), "artifact must be captured tool output, not synthesized host output")
			require.Equal(t, "native-artifact-output\n", string(stdout))
		}
		sum := sha256.Sum256(output)
		evidence.OutputSource = "tool_output"
		evidence.OutputSHA256 = hex.EncodeToString(sum[:])
		if i == 0 {
			inputRef = tc.Status.OutputArtifacts[0].ArtifactRef
		}
		require.NoError(t, h.persist())
	}
	require.NoError(t, checkParkedOwner(ctx, c, f.owner))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(f.session), f.session))
	require.Nil(t, f.session.Status.Sandbox)
	h.report.ToolCallsValidatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	require.NoError(t, h.persist())
}

func readInvocationArtifact(ctx context.Context, executable, kubeconfig string, env []string, ref string, run func(*exec.Cmd) error) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, "--kubeconfig", kubeconfig, "artifact", "store", "get", ref)
	cmd.Env = env
	var output bytes.Buffer
	cmd.Stdout = &limitedBuffer{buffer: &output, remaining: 64 << 10}
	var diagnostic bytes.Buffer
	stderr := newDiagnosticWriter(&diagnostic, 1024)
	cmd.Stderr = stderr
	err := run(cmd)
	_ = stderr.Close()
	if err != nil {
		return nil, fmt.Errorf("private artifact read failed: %s; stderr=%s", invocationDiagnostic(err.Error(), 256), diagnostic.String())
	}
	return output.Bytes(), nil
}

func (h *nativeHarness) fetchArtifact(t *testing.T, ref string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	output, err := readInvocationArtifact(ctx, h.cmd.Path, filepath.Join(h.support, "kubeconfig"), h.cmd.Env, ref, func(cmd *exec.Cmd) error { return cmd.Run() })
	require.NoError(t, err)
	return output
}

type limitedBuffer struct {
	buffer    *bytes.Buffer
	remaining int
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, fmt.Errorf("bounded fixture output exceeded")
	}
	w.remaining -= len(p)
	return w.buffer.Write(p)
}

func validateAuthorityWiring(a api.SandboxExecutionAuthority, d appsv1.Deployment) error {
	if !a.Spec.Enabled || a.Spec.InstallationID == "" || a.Spec.TransportSecretName == "" {
		return fmt.Errorf("isolated execution authority not enabled")
	}
	for _, container := range d.Spec.Template.Spec.Containers {
		if container.Name != "operator" {
			continue
		}
		env := map[string]string{}
		for _, v := range container.Env {
			env[v.Name] = v.Value
		}
		if env["AP_EXECUTION_AUTHORITY"] != a.Namespace+"/"+a.Name || env["AP_DESKTOP_EXECUTION_BRIDGE_SECRET"] != a.Namespace+"/"+a.Spec.TransportSecretName {
			return fmt.Errorf("operator runtime and authority transport references differ")
		}
		return nil
	}
	return fmt.Errorf("operator container missing")
}

func persistInvocationStatus(tc *api.ToolCall, evidence *invocationEvidence, persist func() error) error {
	observation := invocationAPIObservation{ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Mode: invocationDiagnostic(string(tc.Spec.Mode), 32)}
	if tc.Status.ExitCode != nil {
		value := *tc.Status.ExitCode
		observation.ExitCode = &value
	}
	if tc.Status.FinishedAt != nil {
		observation.FinishedAt = tc.Status.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	for _, c := range tc.Status.Conditions {
		if len(observation.Conditions) == 8 {
			observation.ConditionsTruncated = true
			break
		}
		observation.Conditions = append(observation.Conditions, invocationCondition{Type: invocationDiagnostic(c.Type, 128), Status: invocationDiagnostic(string(c.Status), 32), Reason: invocationDiagnostic(c.Reason, 128), Message: invocationDiagnostic(c.Message, 2048)})
	}
	if e := tc.Status.Execution; e != nil {
		observation.AttemptID = invocationDiagnostic(e.AttemptID, 128)
		observation.SandboxKind = invocationDiagnostic(e.SandboxKind, 128)
		observation.DispatchState = invocationDiagnostic(e.DispatchState, 128)
		if e.TerminatedAt != nil {
			observation.TerminatedAt = e.TerminatedAt.UTC().Format(time.RFC3339Nano)
		}
		if e.CleanupCompletedAt != nil {
			observation.CleanupCompletedAt = e.CleanupCompletedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	evidence.APIObservation = observation
	if err := persist(); err != nil {
		return fmt.Errorf("persist ToolCall diagnostics: %w", err)
	}
	return nil
}
func observeInvocationStatus(tc *api.ToolCall, evidence *invocationEvidence, persist func() error) error {
	if err := persistInvocationStatus(tc, evidence, persist); err != nil {
		return err
	}
	if apimeta.IsStatusConditionTrue(tc.Status.Conditions, api.ToolCallConditionFailed) {
		return fmt.Errorf("ToolCall %s failed (sanitized API observation persisted)", tc.Name)
	}
	return nil
}

func (h *nativeHarness) captureInvocationBirth(ctx context.Context, r host.Record, evidence *invocationEvidence) error {
	if evidence.Physical.PID != 0 {
		return nil
	}
	domain, err := native.AcceptanceObserveDomain(ctx, r.Ownership)
	if err != nil {
		if r.State.Phase == host.Gone {
			return fmt.Errorf("missed physical birth before domain cleanup: %w", err)
		}
		return nil
	}
	evidence.AttemptID = r.Scope.AttemptID
	evidence.PolicyDigest = r.Scope.PolicyDigest
	evidence.Handle = string(r.Ownership.Handle)
	evidence.Directory = r.Ownership.Directory
	evidence.Physical = domain.Physical
	evidence.Helper = domain.Helper
	evidence.Supervisor = domain.Supervisor
	evidence.BirthObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return h.persist()
}

func (h *nativeHarness) observeInvocationCleanup(tc *api.ToolCall, r host.Record, evidence *invocationEvidence) (bool, error) {
	if tc.Status.Execution == nil || tc.Status.Execution.TerminatedAt == nil || tc.Status.Execution.CleanupCompletedAt == nil {
		return false, nil
	}
	ready, err := h.observeHostInvocationCleanup(r, evidence)
	if err != nil || !ready {
		return ready, err
	}
	evidence.ControllerTerminatedAt = tc.Status.Execution.TerminatedAt.UTC().Format(time.RFC3339Nano)
	evidence.ControllerCleanedAt = tc.Status.Execution.CleanupCompletedAt.UTC().Format(time.RFC3339Nano)
	return true, h.persist()
}

func (h *nativeHarness) observeHostInvocationCleanup(r host.Record, evidence *invocationEvidence) (bool, error) {
	if evidence.Physical.PID == 0 {
		return false, fmt.Errorf("no captured native physical identity")
	}
	if r.State.Phase != host.Gone || r.State.TerminatedAt.IsZero() || r.State.CleanedAt.IsZero() || r.State.Error != "" {
		return false, nil
	}
	for _, actor := range []struct {
		id     native.ProcessIdentity
		absent *bool
	}{{evidence.Physical, &evidence.PhysicalAbsent}, {evidence.Helper, &evidence.HelperAbsent}, {evidence.Supervisor, &evidence.SupervisorAbsent}} {
		gone, err := native.AcceptanceProcessAbsent(actor.id)
		if err != nil {
			return false, err
		}
		if !gone {
			return false, nil
		}
		*actor.absent = true
	}
	_, err := os.Lstat(r.Ownership.Directory)
	if !os.IsNotExist(err) {
		return false, fmt.Errorf("owned guest directory not positively removed: %v", err)
	}
	evidence.DomainRemoved = true
	evidence.CleanupObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	evidence.HostTerminatedAt = r.State.TerminatedAt.UTC().Format(time.RFC3339Nano)
	evidence.HostCleanedAt = r.State.CleanedAt.UTC().Format(time.RFC3339Nano)
	return true, h.persist()
}
