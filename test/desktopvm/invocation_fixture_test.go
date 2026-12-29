//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"strings"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/require"
)

func TestInvocationFixtureUsesRealClassAndParkedOwner(t *testing.T) {
	f := newInvocationFixture("sha256:"+strings.Repeat("a", 64), strings.Repeat("b", 64))
	require.Equal(t, "native-acceptance-parked", f.owner.Spec.Class)
	require.Empty(t, f.owner.Status.Phase)
	require.Empty(t, f.owner.Spec.AgentIdentity)
	require.Equal(t, api.SandboxLifetimeInvocation, f.class.Spec.ExecutionLifetime)
	require.Equal(t, "desktop-vm", f.class.Spec.Sandbox.Kind)
	require.Equal(t, "sha256:"+strings.Repeat("a", 64), f.class.Spec.Image)
	require.Empty(t, f.session.Status.Conditions, "installed controllers, never the harness, must stamp readiness")
	require.Empty(t, f.session.Spec.Agent)
	require.Empty(t, f.toolkit.Spec.Env.Allowed)
	require.Contains(t, f.class.Spec.Tools[0].Command[2], "/work/in/*/input.html")
	require.Contains(t, f.class.Spec.Tools[0].Command[2], "test ! -e /work/native-marker")
}

func TestInvocationResultRejectsFallbackOrIncompleteCleanup(t *testing.T) {
	tc := &api.ToolCall{}
	require.Error(t, validateInvocationResult(tc))
	// A pod-success condition must never substitute for invocation evidence.
	tc.Status.ExitCode = new(int32)
	require.Error(t, validateInvocationResult(tc))
}

func TestInvocationResultRequiresSuccessfulFreshCompletedNativeAttempt(t *testing.T) {
	now := metav1.Now()
	later := metav1.NewTime(now.Add(time.Second))
	valid := api.ToolCall{Status: api.ToolCallStatus{ExitCode: new(int32), Conditions: []metav1.Condition{{Type: api.ToolCallConditionSucceeded, Status: metav1.ConditionTrue}}, OutputArtifacts: []api.OutputArtifact{{Path: "work/result.html", ArtifactRef: "file://fixture/output"}}, Execution: &api.InvocationExecutionStatus{SandboxKind: "desktop-vm", Sandbox: &api.SandboxHandle{Kind: "desktop-vm", Ref: "bound"}, DispatchState: "completed", TerminatedAt: &now, CleanupCompletedAt: &later}}}
	require.NoError(t, validateInvocationResult(&valid))
	for _, change := range []string{"pod", "prewarmed", "unterminated", "uncleaned", "pending", "wrong-artifact", "absolute-artifact", "missing-ref", "reversed-time"} {
		t.Run(change, func(t *testing.T) {
			tc := valid.DeepCopy()
			switch change {
			case "pod":
				tc.Status.Execution.Sandbox.Kind = "pod"
			case "prewarmed":
				tc.Status.Execution.Sandbox.Prewarmed = true
			case "unterminated":
				tc.Status.Execution.TerminatedAt = nil
			case "uncleaned":
				tc.Status.Execution.CleanupCompletedAt = nil
			case "pending":
				tc.Status.Execution.DispatchState = "pending"
			case "wrong-artifact":
				tc.Status.OutputArtifacts[0].Path = "/workspace/result.html"
			case "absolute-artifact":
				tc.Status.OutputArtifacts[0].Path = "/work/result.html"
			case "missing-ref":
				tc.Status.OutputArtifacts[0].ArtifactRef = ""
			case "reversed-time":
				tc.Status.Execution.TerminatedAt = &later
				tc.Status.Execution.CleanupCompletedAt = &now
			}
			require.Error(t, validateInvocationResult(tc))
		})
	}
}

func TestInvocationOutputFailureDiagnosticIsBoundedAndSanitized(t *testing.T) {
	now := metav1.Now()
	tc := &api.ToolCall{Status: api.ToolCallStatus{ExitCode: new(int32), Conditions: []metav1.Condition{{Type: api.ToolCallConditionSucceeded, Status: metav1.ConditionTrue}}, Execution: &api.InvocationExecutionStatus{SandboxKind: "desktop-vm", Sandbox: &api.SandboxHandle{Kind: "desktop-vm", Ref: "bound"}, DispatchState: "completed", TerminatedAt: &now, CleanupCompletedAt: &now}}}
	err := validateInvocationResult(tc)
	require.ErrorContains(t, err, "count=0")
	require.ErrorContains(t, err, "firstRefPresent=false")
	tc.Status.OutputArtifacts = []api.OutputArtifact{{Path: "/work/result.html", ArtifactRef: "https://store/?signature=never-display"}}
	err = validateInvocationResult(tc)
	require.ErrorContains(t, err, "count=1")
	require.ErrorContains(t, err, `firstPath="/work/result.html"`)
	require.ErrorContains(t, err, "firstRefPresent=true")
	require.NotContains(t, err.Error(), "never-display")
	for _, path := range []string{"https://store/?signature=never-display", "secret=never-display", strings.Repeat("x", 20000)} {
		tc.Status.OutputArtifacts[0].Path = path
		err = validateInvocationResult(tc)
		require.Error(t, err)
		require.LessOrEqual(t, len(err.Error()), 512)
		require.NotContains(t, err.Error(), "never-display")
	}
}
