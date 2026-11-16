//go:build e2e

package e2e

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/controllers/toolcall"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
	toolspecregistry "github.com/authzed/openagentprimitives/pkg/tools/toolspec/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type desktopCallFixture struct {
	r      *toolcall.Reconciler
	host   *DesktopVMFixture
	owner  *api.AgentSession
	bundle *api.SpiceboxSession
}

func newDesktopCallFixture(t *testing.T) *desktopCallFixture {
	t.Helper()
	env := testenv.Start(t)
	ctx := context.Background()
	registry, err := toolspecregistry.NewWithBuiltins(env.Client)
	require.NoError(t, err)
	r := &toolcall.Reconciler{Client: env.Client, APIReader: env.Client, Scheme: env.Scheme, Store: blobstore.NewMem(), ToolkitRegistry: registry}
	host := ConfigureDesktopVMFixture(t, r)
	owner := &api.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "desktop-fixture", Namespace: "default"}, Spec: api.AgentSessionSpec{Class: "fixture", Prompt: api.PromptSource{Inline: "controlled synthetic command"}}}
	require.NoError(t, r.Client.Create(ctx, owner))
	sp := &api.SpiceboxToolspec{ObjectMeta: metav1.ObjectMeta{Name: "desktop-fixture-spec"}, Spec: api.SpiceboxToolspecSpec{Name: "desktop-fixture-spec", Version: "1", Toolkit: api.ToolspecToolkitRef{Name: "git", Revision: "2026-04-24"}, AllowSubcommands: []string{"status"}}}
	require.NoError(t, r.Client.Create(ctx, sp))
	sp.Status.Conditions = []metav1.Condition{{Type: "Valid", Status: metav1.ConditionTrue, Reason: "SyntheticFixture", LastTransitionTime: metav1.Now()}}
	require.NoError(t, r.Client.Status().Update(ctx, sp))
	command := []string{"/bin/sh", "-c", "printf '%s' '" + DesktopFixtureHTML + "' > result.html; printf 'captured-html'"}
	cls := &api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Image: DesktopFixtureImage, Sandbox: api.SandboxBackend{Kind: "desktop-vm", Config: &apiextensions.JSON{Raw: []byte(`{"profile":"offline-kind-v1","manifestSHA256":"` + DesktopFixtureManifest + `"}`)}}, Resources: api.SpiceboxResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("3Gi"), EphemeralStorage: resource.MustParse("12Gi")}, Tools: []api.SpiceboxTool{{Name: "git", Command: command}}, Toolspecs: []api.ToolspecRef{{Name: sp.Name}}}
	bundle := &api.SpiceboxSession{ObjectMeta: metav1.ObjectMeta{Name: "desktop-bundle", Namespace: "default", Labels: map[string]string{"agentprimitives.authzed.com/agentsession": owner.Name}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: owner.Name, UID: owner.UID}}}, Spec: api.SpiceboxSessionSpec{Class: "fixture", Workspace: api.WorkspaceConfig{Mode: api.WorkspaceIsolated}}}
	require.NoError(t, r.Client.Create(ctx, bundle))
	bundle.Status.ResolvedClass = cls
	bundle.Status.EffectiveToolspecs = []string{sp.Name}
	bundle.Status.Conditions = []metav1.Condition{{Type: api.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue, Reason: "SyntheticFixture", LastTransitionTime: metav1.Now()}}
	require.NoError(t, r.Client.Status().Update(ctx, bundle))
	return &desktopCallFixture{r: r, host: host, owner: owner, bundle: bundle}
}
func (f *desktopCallFixture) createCall(t *testing.T, name string) *api.ToolCall {
	t.Helper()
	ctx := context.Background()
	ref, err := f.r.Store.Put(ctx, "default/"+f.bundle.Name+"/input", strings.NewReader("synthetic input"))
	require.NoError(t, err)
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: f.owner.Name, UID: f.owner.UID}}}, Spec: api.ToolCallSpec{Session: f.bundle.Name, Tool: "git", Args: []string{"status"}, Timeout: metav1.Duration{Duration: time.Minute}, InputArtifacts: []api.InputArtifact{{Path: "input.txt", ArtifactRef: string(ref)}}, CaptureOutputs: []string{"/work/result.html"}}}
	require.NoError(t, f.r.Client.Create(ctx, tc))
	return tc
}
func (f *desktopCallFixture) reconcile(t *testing.T, tc *api.ToolCall) {
	t.Helper()
	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
	require.NoError(t, err)
	require.NoError(t, f.r.Client.Get(context.Background(), client.ObjectKeyFromObject(tc), tc))
}
func hasDesktopCondition(tc *api.ToolCall, kind string) bool {
	for _, c := range tc.Status.Conditions {
		if c.Type == kind && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}
func fixtureArtifact(t *testing.T, s artifactstore.Store, ref string) string {
	t.Helper()
	r, err := s.Get(context.Background(), artifactstore.Ref(ref))
	require.NoError(t, err)
	defer r.Close()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}
func TestDesktopVMInvocationCapturesArtifactAndSecondHandle(t *testing.T) {
	f := newDesktopCallFixture(t)
	var previous string
	for _, name := range []string{"first-invocation", "second-invocation"} {
		tc := f.createCall(t, name)
		for i := 0; i < 8 && !hasDesktopCondition(tc, api.ToolCallConditionSucceeded) && !hasDesktopCondition(tc, api.ToolCallConditionFailed); i++ {
			f.reconcile(t, tc)
		}
		require.True(t, hasDesktopCondition(tc, api.ToolCallConditionSucceeded), "real invocation failed: %+v", tc.Status)
		require.NotNil(t, tc.Status.ExitCode)
		assert.Zero(t, *tc.Status.ExitCode)
		assert.Equal(t, "captured-html", fixtureArtifact(t, f.r.Store, tc.Status.StdoutArtifactRef))
		require.Len(t, tc.Status.OutputArtifacts, 1)
		assert.Equal(t, DesktopFixtureHTML, fixtureArtifact(t, f.r.Store, tc.Status.OutputArtifacts[0].ArtifactRef))
		require.NotNil(t, tc.Status.Execution)
		require.NotNil(t, tc.Status.Execution.Sandbox)
		assert.Equal(t, "desktop-vm", tc.Status.Execution.Sandbox.Kind)
		assert.NotEqual(t, previous, tc.Status.Execution.Sandbox.Ref)
		previous = tc.Status.Execution.Sandbox.Ref
		for i := 0; i < 8 && tc.Status.Execution.CleanupCompletedAt == nil; i++ {
			f.reconcile(t, tc)
			time.Sleep(10 * time.Millisecond)
		}
		require.NotNil(t, tc.Status.Execution.TerminatedAt)
		require.NotNil(t, tc.Status.Execution.CleanupCompletedAt)
	}
	assert.Nil(t, f.bundle.Status.Sandbox, "invocation bundles never get a session guest")
	require.NoError(t, f.host.Bootstrap.Check(context.Background(), f.r.Client), "status generation initialization must not trip pinned host authority")
}

func TestDesktopVMInvocationMissingBackendNeverFallsBack(t *testing.T) {
	f := newDesktopCallFixture(t)
	delete(f.r.Runtimes, "desktop-vm")
	tc := f.createCall(t, "missing-backend")
	for i := 0; i < 3 && !hasDesktopCondition(tc, api.ToolCallConditionFailed); i++ {
		f.reconcile(t, tc)
	}
	require.True(t, hasDesktopCondition(tc, api.ToolCallConditionFailed))
	assert.False(t, hasDesktopCondition(tc, api.ToolCallConditionSucceeded))
	assert.Nil(t, tc.Status.Execution)
	assert.Nil(t, f.bundle.Status.Sandbox)
	f.host.mu.Lock()
	defer f.host.mu.Unlock()
	assert.Empty(t, f.host.workers, "missing trusted backend cannot provision a physical guest")
}
