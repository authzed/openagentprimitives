//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"fmt"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const fixtureName = "native-acceptance"
const fixtureInput = "captured from the offline guest"
const fixtureHTML = "<!doctype html><html><title>Native invocation</title><body><p>captured from the offline guest</p></body></html>\n"

// Only these fixed synthetic commands enter the guest. Each waits briefly so
// the host can capture its physical birth before normal invocation teardown.
// No caller-controlled shell interpolation or host/cluster network traffic.
const fixtureCommand = `set -eu
 test -d /work && test ! -L /work
 test ! -e /work/native-marker
 case "$1" in
 seed) cat > /work/result.html ;;
 report) set -- /work/in/*/input.html; test "$#" -eq 1
 { printf '<!doctype html><html><title>Native invocation</title><body><p>'; cat "$1"; printf '</p></body></html>\n'; } > /work/result.html ;;
 *) exit 64 ;;
 esac
 printf marker > /work/native-marker
 printf 'native-artifact-output\n'
 sleep 20
`

type invocationFixture struct {
	owner    *api.AgentSession
	toolkit  *api.SpiceboxToolkit
	toolspec *api.SpiceboxToolspec
	class    *api.SpiceboxClass
	session  *api.SpiceboxSession
}

func newInvocationFixture(image, manifest string) invocationFixture {
	effects := api.ToolkitEffects{Reads: []string{"filesystem"}, Writes: []string{"filesystem"}, Network: api.ToolkitNetworkEffect{Destinations: []string{}}, Filesystem: api.ToolkitFsEffect{Paths: []string{"{cwd}"}}, Creds: api.ToolkitCredsEffect{Required: []string{}, Writes: []string{}}}
	return invocationFixture{
		// An intentionally absent class parks the real AgentSession reconciler at
		// ClassResolved=False, before runner creation. This fixture tests ToolCall
		// APIs, not an LLM turn. The live test proves this gate and zero session pods.
		owner:    &api.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: fixtureName, Namespace: "default"}, Spec: api.AgentSessionSpec{Class: fixtureName + "-parked", Prompt: api.PromptSource{Inline: "No model turn: native ToolCall API acceptance"}}},
		toolkit:  &api.SpiceboxToolkit{ObjectMeta: metav1.ObjectMeta{Name: fixtureName}, Spec: api.SpiceboxToolkitSpec{Name: fixtureName, Version: "1", ToolkitRevision: "native-v1", Target: api.ToolkitTarget{Binary: fixtureName}, Parser: api.ToolkitParserConfig{Kind: "declarative"}, Env: api.ToolkitEnv{Allowed: []api.ToolkitEnvVar{}}, Permission: &authz.Permission{StateImpact: "stateless"}, Subcommands: []api.ToolkitSubcommand{{Path: []string{"seed"}, Effects: effects}, {Path: []string{"report"}, Effects: effects}}}},
		toolspec: &api.SpiceboxToolspec{ObjectMeta: metav1.ObjectMeta{Name: fixtureName}, Spec: api.SpiceboxToolspecSpec{Name: fixtureName, Version: "1", Toolkit: api.ToolspecToolkitRef{Name: fixtureName, Revision: "native-v1"}, AllowSubcommands: []string{"seed", "report"}}},
		class:    &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: fixtureName}, Spec: api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Network: api.SpiceboxNetwork{Mode: "none"}, Image: image, Resources: api.SpiceboxResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("3Gi"), EphemeralStorage: resource.MustParse("12Gi")}, Sandbox: api.SandboxBackend{Kind: "desktop-vm", Config: &apiextensions.JSON{Raw: []byte(fmt.Sprintf(`{"profile":"offline-kind-v1","manifestSHA256":%q}`, manifest))}}, Tools: []api.SpiceboxTool{{Name: fixtureName, Command: []string{"/bin/sh", "-c", fixtureCommand, "native-acceptance"}}}, Toolspecs: []api.ToolspecRef{{Name: fixtureName}}}},
		session:  &api.SpiceboxSession{ObjectMeta: metav1.ObjectMeta{Name: fixtureName, Namespace: "default", Labels: map[string]string{"agentprimitives.authzed.com/agentsession": fixtureName}}, Spec: api.SpiceboxSessionSpec{Class: fixtureName, Workspace: api.WorkspaceConfig{Mode: api.WorkspaceIsolated}}},
	}
}

func validateInvocationResult(tc *api.ToolCall) error {
	e := tc.Status.Execution
	if e == nil || e.Sandbox == nil || e.SandboxKind != "desktop-vm" || e.Sandbox.Kind != "desktop-vm" || e.Sandbox.Prewarmed || e.Sandbox.Ref == "" {
		return fmt.Errorf("call lacks a fresh desktop-vm invocation binding")
	}
	if tc.Status.ExitCode == nil || *tc.Status.ExitCode != 0 {
		return fmt.Errorf("guest command did not exit successfully")
	}
	success := false
	for _, c := range tc.Status.Conditions {
		if c.Type == api.ToolCallConditionSucceeded && c.Status == metav1.ConditionTrue {
			success = true
		}
	}
	if !success || e.DispatchState != "completed" || e.TerminatedAt == nil || e.CleanupCompletedAt == nil {
		return fmt.Errorf("call has incomplete dispatch, physical termination or cleanup")
	}
	if e.CleanupCompletedAt.Before(e.TerminatedAt) {
		return fmt.Errorf("cleanup timestamp precedes termination")
	}
	// Native harvesting, like tar, records the path without its leading slash.
	if len(tc.Status.OutputArtifacts) != 1 || tc.Status.OutputArtifacts[0].Path != "work/result.html" || tc.Status.OutputArtifacts[0].ArtifactRef == "" {
		path, refPresent := "", false
		if len(tc.Status.OutputArtifacts) > 0 {
			path = invocationDiagnostic(tc.Status.OutputArtifacts[0].Path, 128)
			refPresent = tc.Status.OutputArtifacts[0].ArtifactRef != ""
		}
		return fmt.Errorf("unexpected captured tool_output HTML: count=%d firstPath=%q firstRefPresent=%t", len(tc.Status.OutputArtifacts), path, refPresent)
	}
	return nil
}

func newInvocationCall(f invocationFixture, ownerRef metav1.OwnerReference, i int, verb, inputRef string) *api.ToolCall {
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("native-call-%d", i), Namespace: "default", OwnerReferences: []metav1.OwnerReference{ownerRef}}, Spec: api.ToolCallSpec{Session: f.session.Name, Tool: fixtureName, Args: []string{verb}, Timeout: metav1.Duration{Duration: 180 * time.Second}, CaptureOutputs: []string{"/work/result.html"}}}
	if i == 0 {
		tc.Spec.Stdin = fixtureInput
	} else {
		tc.Spec.InputArtifacts = []api.InputArtifact{{Path: "input.html", ArtifactRef: inputRef}}
	}
	return tc
}
