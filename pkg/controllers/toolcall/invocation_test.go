package toolcall

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	corev1 "k8s.io/api/core/v1"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
	"github.com/authzed/openagentprimitives/pkg/controllers/spiceboxsession"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
	"github.com/authzed/openagentprimitives/pkg/tools/exec"
	execfake "github.com/authzed/openagentprimitives/pkg/tools/exec/fake"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	toolspecregistry "github.com/authzed/openagentprimitives/pkg/tools/toolspec/registry"
	"github.com/authzed/openagentprimitives/pkg/web/gateway"
)

// Removing the invocation exception from the handle readiness gate breaks this:
// configuration-ready invocation bundles deliberately have no session sandbox.
func TestInvocationValidationDoesNotRequireSessionGuest(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	tc := ownedToolCall("default", "parent", "bundle")
	tc.UID = "call-uid"
	bundle := bundleFor("default", "bundle", "parent")
	bundle.Spec.Workspace.Mode = api.WorkspaceIsolated
	bundle.Status.ResolvedClass = &api.SpiceboxClassSpec{
		ExecutionLifetime: api.SandboxLifetimeInvocation,
		Tools:             []api.SpiceboxTool{{Name: "git", Command: []string{"git"}}},
	}
	bundle.Status.Conditions = []metav1.Condition{{Type: api.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue}}
	parent := &api.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "default", UID: "uid-1"}}
	r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(bundle, parent).Build()}
	resolved, reason, err := r.validate(context.Background(), tc)
	require.NoError(t, err)
	require.NotNil(t, resolved, "configuration-ready invocation was refused: %s", reason)
}

// invocationRuntime is a provider boundary double: its durable attempt ledger
// survives replacement of Reconciler, as a real broker ledger must.
type invocationRuntime struct {
	leaseKey      ed25519.PublicKey
	leaseVerifier *executionlease.Verifier
	plainRuntime
	mu                   sync.Mutex
	request              *sandboxkinds.InvocationRequest
	handle               sandboxkinds.Handle
	physicalGuestCreates int
	ensureHandles        []sandboxkinds.Handle
	hydrateHandles       []sandboxkinds.Handle
	execHandles          []sandboxkinds.Handle
	harvestHandles       []sandboxkinds.Handle
	teardownHandles      []sandboxkinds.Handle
	revoked              bool
	cleaned              bool
	cleanupReady         bool
	pending              bool
	cleanupError         string
	omitObservation      bool
	observedAt           time.Time
	executor             exec.Executor
}

func (f *invocationRuntime) RecoverInvocation(_ context.Context, id sandboxkinds.InvocationIdentity) (sandboxkinds.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.handle.Ref == "" {
		f.handle = sandboxkinds.Handle{Kind: "invocation-test", Ref: string(id.ToolCallUID) + "/" + id.AttemptID}
	}
	return f.handle, nil
}
func (f *invocationRuntime) EnsureInvocation(_ context.Context, req sandboxkinds.InvocationRequest) (sandboxkinds.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revoked {
		return sandboxkinds.Handle{}, fmt.Errorf("attempt tombstoned")
	}
	if f.request == nil {
		cp := req
		f.request = &cp
		f.physicalGuestCreates++
	} else if !reflect.DeepEqual(*f.request, req) {
		return sandboxkinds.Handle{}, fmt.Errorf("attempt changed")
	}
	f.ensureHandles = append(f.ensureHandles, f.handle)
	return f.handle, nil
}
func (f *invocationRuntime) Status(_ context.Context, h sandboxkinds.Handle) (sandboxkinds.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := sandboxkinds.Status{Phase: sandboxkinds.PhaseReady}
	if f.pending {
		st.Phase = sandboxkinds.PhasePending
	}
	if f.revoked {
		now := f.observedAt
		st.Invocation = &sandboxkinds.InvocationObservation{RevokedAt: &now}
		if f.cleaned {
			st.Phase = sandboxkinds.PhaseGone
			st.Invocation.TerminatedAt = &now
			st.Invocation.CleanupCompletedAt = &now
		}
	}
	if st.Invocation != nil {
		st.Invocation.CleanupError = f.cleanupError
	}
	if f.omitObservation {
		st.Invocation = nil
	}
	return st, nil
}
func (f *invocationRuntime) Executor(h sandboxkinds.Handle) (exec.Executor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execHandles = append(f.execHandles, h)
	return f.executor, nil
}
func (f *invocationRuntime) PutFile(_ context.Context, h sandboxkinds.Handle, _ string, _ []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hydrateHandles = append(f.hydrateHandles, h)
	return nil
}
func (f *invocationRuntime) GetFile(_ context.Context, h sandboxkinds.Handle, _ string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.harvestHandles = append(f.harvestHandles, h)
	return []byte("output"), nil
}
func (f *invocationRuntime) Revoke(_ context.Context, _ sandboxkinds.Handle, _ sandboxkinds.RevocationRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = true
	return nil
}
func (f *invocationRuntime) Teardown(_ context.Context, h sandboxkinds.Handle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teardownHandles = append(f.teardownHandles, h)
	f.cleaned = f.cleanupReady
	return nil
}

func invocationFixture(t *testing.T) (*Reconciler, *api.ToolCall, *resolvedCall, *invocationRuntime) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	tc := ownedToolCall("default", "parent", "bundle")
	tc.UID = "call-uid"
	tc.Finalizers = []string{api.FinalizerToolCall}
	bundle := bundleFor("default", "bundle", "parent")
	bundle.UID = "bundle-uid"
	bundle.Spec.Workspace.Mode = api.WorkspaceIsolated
	bundle.Status.ResolvedClass = &api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation, Sandbox: api.SandboxBackend{Kind: "invocation-test"}, Tools: []api.SpiceboxTool{{Name: "git", Command: []string{"git"}}}}
	bundle.Status.Conditions = []metav1.Condition{{Type: api.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue}}
	parent := &api.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "default", UID: "uid-1"}}
	binder := execfake.New()
	binder.Program("default/guest:sandbox", execfake.Response{ExitCode: 0})
	f := &invocationRuntime{executor: binder.For("default", "guest", "sandbox"), observedAt: time.Now().Truncate(time.Second)}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tc, bundle, parent, &api.SandboxExecutionAuthority{}, &api.SandboxExecutionLease{}).WithObjects(tc, bundle, parent).Build()
	r := &Reconciler{Client: c, Runtimes: sandboxkinds.Runtimes{"invocation-test": f}, Store: blobstore.NewMem()}
	configureExecutionAuthority(t, r, f)
	return r, tc, &resolvedCall{session: bundle, tool: bundle.Status.ResolvedClass.Tools[0]}, f
}

func TestInvocationBindingUsesOneGuestForEveryOperation(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, f := invocationFixture(t)
	b, err := r.resolveExecutionBinding(ctx, tc, resolved)
	b.stop()
	require.NoError(t, err)
	ref, err := r.Store.Put(ctx, "default/bundle/input", strings.NewReader("input"))
	require.NoError(t, err)
	require.NoError(t, r.hydrateBoundInputs(ctx, b, string(tc.UID), []api.InputArtifact{{Path: "a", ArtifactRef: string(ref)}}))
	_, err = b.executor.Exec(ctx, exec.Request{Command: []string{"git"}})
	require.NoError(t, err)
	tc.Spec.CaptureOutputs = []string{"/work/result.html"}
	outputs, err := r.harvestBoundOutputs(ctx, b, resolved.session, tc)
	require.NoError(t, err)
	require.Len(t, outputs, 1)
	require.Equal(t, "work/result.html", outputs[0].Path, "native harvest matches tar slash-stripped output path contract")
	require.NotEmpty(t, outputs[0].ArtifactRef)
	require.EqualValues(t, len("output"), outputs[0].Size)
	done, err := r.reconcileInvocationCleanup(ctx, tc, "test")
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, f.handle, f.hydrateHandles[0])
	require.Equal(t, f.handle, f.execHandles[0])
	require.Equal(t, f.handle, f.harvestHandles[0])
	require.Equal(t, f.handle, f.teardownHandles[0])
	require.Equal(t, 1, f.physicalGuestCreates)
	require.Nil(t, tc.Status.Execution.CleanupCompletedAt, "revoke ack and exec closure are not cleanup")
	f.cleanupReady = true
	done, err = r.reconcileInvocationCleanup(ctx, tc, "test")
	require.NoError(t, err)
	require.True(t, done)
}

func TestInvocationBindingAdmissionFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*Reconciler, *api.ToolCall, *resolvedCall)
	}{
		{"credentials", func(_ *Reconciler, tc *api.ToolCall, _ *resolvedCall) {
			tc.Spec.Credentials = []api.CredentialDescriptor{{}}
		}},
		{"snapshot", func(_ *Reconciler, tc *api.ToolCall, _ *resolvedCall) {
			tc.Spec.PreDispatchSnapshot = &api.PreDispatchSnapshot{}
		}},
		{"shared workspace", func(_ *Reconciler, _ *api.ToolCall, c *resolvedCall) {
			c.session.Spec.Workspace.Mode = api.WorkspaceShared
		}},
		{"session agent", func(_ *Reconciler, _ *api.ToolCall, c *resolvedCall) { c.session.Spec.Agent = "identity" }},
		{"missing revocable/native interfaces", func(r *Reconciler, _ *api.ToolCall, _ *resolvedCall) { r.Runtimes["invocation-test"] = plainRuntime{} }},
		{"recreated owner", func(r *Reconciler, _ *api.ToolCall, _ *resolvedCall) {
			var p api.AgentSession
			require.NoError(t, r.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "parent"}, &p))
			require.NoError(t, r.Client.Delete(context.Background(), &p))
			p.ResourceVersion = ""
			p.UID = "new-uid"
			require.NoError(t, r.Client.Create(context.Background(), &p))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, tc, c, f := invocationFixture(t)
			test.mutate(r, tc, c)
			guardBinding2, err := r.resolveExecutionBinding(context.Background(), tc, c)
			guardBinding2.stop()
			require.Error(t, err)
			require.Zero(t, f.physicalGuestCreates)
		})
	}
}

func TestInvocationBindingSurvivesLostHandleWriteAndRejectsChangedIntent(t *testing.T) {
	ctx := context.Background()
	r, tc, c, f := invocationFixture(t)
	b, err := r.resolveExecutionBinding(ctx, tc, c)
	b.stop()
	require.NoError(t, err)
	// Simulate a durable intent whose later handle update was lost.
	tc.Status.Execution.Sandbox = nil
	require.NoError(t, r.Client.Status().Update(ctx, tc))
	restarted := *r
	again, err := restarted.resolveExecutionBinding(ctx, tc, c)
	again.stop()
	require.NoError(t, err)
	require.Equal(t, b.handle, again.handle)
	require.Equal(t, 1, f.physicalGuestCreates)
	tc.Spec.Args = []string{"changed"}
	guardBinding5, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding5.stop()
	require.Error(t, err)
	require.Equal(t, 1, f.physicalGuestCreates)
}

func TestInvocationCleanupRecoversWithoutParentAndNeverProvisions(t *testing.T) {
	ctx := context.Background()
	r, tc, c, f := invocationFixture(t)
	guardBinding6, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding6.stop()
	require.NoError(t, err)
	tc.Status.Execution.Sandbox = nil
	require.NoError(t, r.Client.Status().Update(ctx, tc))
	require.NoError(t, r.Client.Delete(ctx, c.session))
	done, err := r.reconcileInvocationCleanup(ctx, tc, "parent gone")
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 1, f.physicalGuestCreates)
	guardBinding7, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding7.stop()
	require.Error(t, err, "tombstoned attempt must never be admitted")
}

func TestInvocationSessionLifetimeKeepsStoredGuest(t *testing.T) {
	r, tc, c, f := invocationFixture(t)
	c.session.Status.ResolvedClass.ExecutionLifetime = api.SandboxLifetimeSession
	c.session.Status.Sandbox = &api.SandboxHandle{Kind: "invocation-test", Ref: "existing"}
	b, err := r.resolveExecutionBinding(context.Background(), tc, c)
	b.stop()
	require.NoError(t, err)
	require.Equal(t, "existing", b.handle.Ref)
	require.Nil(t, tc.Status.Execution)
	require.Zero(t, f.physicalGuestCreates)
}

func TestInvocationBundleIsReadyWithoutBootingGuest(t *testing.T) {
	ctx := context.Background()
	r, _, c, f := invocationFixture(t)
	c.session.Spec.Class = "invocation-class"
	c.session.Finalizers = []string{api.FinalizerSpiceboxSession}
	require.NoError(t, r.Client.Update(ctx, c.session))
	class := &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: "invocation-class"}, Spec: *c.session.Status.ResolvedClass}
	require.NoError(t, r.Client.Create(ctx, class))
	reconciler := &spiceboxsession.Reconciler{Client: r.Client, Runtimes: r.Runtimes}
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c.session)})
	require.NoError(t, err)
	var got api.SpiceboxSession
	require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(c.session), &got))
	require.Nil(t, got.Status.Sandbox, "invocation readiness must never Ensure a session guest")
	require.Zero(t, f.physicalGuestCreates)
	var ready bool
	for _, c := range got.Status.Conditions {
		if c.Type == api.SpiceboxSessionConditionReady && c.Status == metav1.ConditionTrue {
			ready = true
		}
	}
	require.True(t, ready, "configuration-only bundle must be Ready")
	before := got.ResourceVersion
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c.session)})
	require.NoError(t, err)
	require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(c.session), &got))
	require.Equal(t, before, got.ResourceVersion, "configuration-only readiness must not self-reconcile by rewriting unchanged status")
}

func TestInvocationTerminalCleanupAndRestartNeverReplay(t *testing.T) {
	for _, state := range []string{dispatchDispatched, dispatchCompleted, "terminal"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			r, tc, c, f := invocationFixture(t)
			guardBinding9, err := r.resolveExecutionBinding(ctx, tc, c)
			guardBinding9.stop()
			require.NoError(t, err)
			tc.Status.Execution.DispatchState = state
			if state == dispatchCompleted {
				code := int32(0)
				tc.Status.ExitCode = &code
			}
			if state == "terminal" {
				r.setFailed(tc, "TestFailure", "already terminal")
			}
			require.NoError(t, r.Client.Status().Update(ctx, tc))
			_, err = r.reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
			require.NoError(t, err)
			var got api.ToolCall
			require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(tc), &got))
			require.False(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
			require.Contains(t, got.Finalizers, api.FinalizerToolCall)
			require.Equal(t, 1, f.physicalGuestCreates)
			require.True(t, f.revoked)
			if state == dispatchDispatched {
				require.Equal(t, dispatchIndeterminate, got.Status.Execution.DispatchState)
			}
			f.cleanupReady = true
			_, err = r.reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
			require.NoError(t, err)
			require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(tc), &got))
			require.NotNil(t, got.Status.Execution.CleanupCompletedAt)
			require.Equal(t, state == dispatchCompleted, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
			require.Equal(t, 1, f.physicalGuestCreates)
		})
	}
}

func TestInvocationBundleRemovalOrRecreatedOwnerStopsAttempt(t *testing.T) {
	for _, remove := range []bool{true, false} {
		t.Run(fmt.Sprintf("remove=%t", remove), func(t *testing.T) {
			ctx := context.Background()
			r, tc, c, f := invocationFixture(t)
			guardBinding10, err := r.resolveExecutionBinding(ctx, tc, c)
			guardBinding10.stop()
			require.NoError(t, err)
			if remove {
				require.NoError(t, r.Client.Delete(ctx, c.session))
			} else {
				c.session.OwnerReferences = []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: "parent", UID: "previous-parent-uid"}}
				require.NoError(t, r.Client.Update(ctx, c.session))
			}
			_, err = r.reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
			require.NoError(t, err)
			require.True(t, f.revoked, "a removed bundle or stale parent owner UID must revoke the attempt")
			require.Equal(t, 1, f.physicalGuestCreates)
		})
	}
}

func invocationPipelineFixture(t *testing.T, mode api.ToolCallMode) (*Reconciler, *api.ToolCall, *invocationRuntime) {
	t.Helper()
	ctx := context.Background()
	r, tc, c, f := invocationFixture(t)
	tc.Spec.Tool = "echo"
	tc.Spec.Mode = mode
	tc.Spec.StreamTokenHash = "synthetic-hash"
	tc.Spec.CaptureOutputs = []string{"/work/result"}
	ref, err := r.Store.Put(ctx, "default/bundle/input", strings.NewReader("input"))
	require.NoError(t, err)
	tc.Spec.InputArtifacts = []api.InputArtifact{{Path: "input", ArtifactRef: string(ref)}}
	require.NoError(t, r.Client.Update(ctx, tc))
	c.session.Status.ResolvedClass.Tools = []api.SpiceboxTool{{Name: "echo", Command: []string{"echo"}}}
	c.session.Status.EffectiveToolspecs = []string{"invocation-echo"}
	require.NoError(t, r.Client.Status().Update(ctx, c.session))
	ts := &api.SpiceboxToolspec{ObjectMeta: metav1.ObjectMeta{Name: "invocation-echo"}, Spec: api.SpiceboxToolspecSpec{Name: "invocation-echo", Version: "1", Toolkit: api.ToolspecToolkitRef{Name: "echo", Revision: "2026-04-25"}, AllowSubcommands: []string{""}}, Status: api.SpiceboxToolspecStatus{Conditions: []metav1.Condition{{Type: api.SpiceboxToolspecConditionValid, Status: metav1.ConditionTrue}}}}
	require.NoError(t, r.Client.Create(ctx, ts))
	r.ToolkitRegistry, err = toolspecregistry.NewWithBuiltins(r.Client)
	require.NoError(t, err)
	binder := execfake.New()
	binder.Program("default/guest:sandbox", execfake.Response{ExitCode: 0})
	binder.ProgramStream("default/guest:sandbox", execfake.StreamResponse{ExitCode: 0})
	f.executor = binder.For("default", "guest", "sandbox")
	r.Registry = gateway.NewRegistry()
	return r, tc, f
}

func TestInvocationSyncAndStreamUseSameBindingAndWaitForCleanup(t *testing.T) {
	for _, mode := range []api.ToolCallMode{api.ToolCallModeSync, api.ToolCallModeStream} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			r, tc, f := invocationPipelineFixture(t, mode)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
			_, err := r.reconcile(ctx, req)
			require.NoError(t, err)
			if mode == api.ToolCallModeStream {
				require.Eventually(t, func() bool {
					var got api.ToolCall
					if r.Client.Get(ctx, req.NamespacedName, &got) != nil {
						return false
					}
					return got.Status.Execution != nil && got.Status.Execution.DispatchState == dispatchCompleted
				}, time.Second, 10*time.Millisecond)
				_, err = r.reconcile(ctx, req)
				require.NoError(t, err)
			}
			var got api.ToolCall
			require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
			require.NotNil(t, got.Status.ExitCode)
			require.Zero(t, *got.Status.ExitCode)
			require.NotEmpty(t, got.Status.OutputArtifacts)
			var bundle api.SpiceboxSession
			require.NoError(t, r.Client.Get(ctx, client.ObjectKey{Namespace: tc.Namespace, Name: tc.Spec.Session}, &bundle))
			require.EqualValues(t, 1, bundle.Status.CallCount, "both invocation modes must record completed process activity")
			require.False(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded), "exec exit zero is insufficient before host destruction")

			f.mu.Lock()
			provisionHandle := f.handle
			hydrateHandles := append([]sandboxkinds.Handle(nil), f.hydrateHandles...)
			execHandles := append([]sandboxkinds.Handle(nil), f.execHandles...)
			harvestHandles := append([]sandboxkinds.Handle(nil), f.harvestHandles...)
			teardownHandles := append([]sandboxkinds.Handle(nil), f.teardownHandles...)
			creates := f.physicalGuestCreates
			f.cleanupReady = true
			f.mu.Unlock()
			require.Len(t, hydrateHandles, 1)
			require.Len(t, execHandles, 1)
			require.Len(t, harvestHandles, 1)
			require.Len(t, teardownHandles, 1)
			require.Equal(t, provisionHandle, hydrateHandles[0])
			require.Equal(t, provisionHandle, execHandles[0])
			require.Equal(t, provisionHandle, harvestHandles[0])
			require.Equal(t, provisionHandle, teardownHandles[0])
			require.Equal(t, 1, creates)
			_, err = r.reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
			require.True(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
			require.NotNil(t, got.Status.Execution.CleanupCompletedAt)
		})
	}
}

func TestInvocationReconcileRejectsCredentialDescriptorsAndSnapshotsBeforeResolution(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%t", snapshot), func(t *testing.T) {
			ctx := context.Background()
			r, tc, _, f := invocationFixture(t)
			tc.Spec.Credentials = []api.CredentialDescriptor{{}}
			if snapshot {
				tc.Spec.PreDispatchSnapshot = &api.PreDispatchSnapshot{}
			}
			require.NoError(t, r.Client.Update(ctx, tc))
			// Broker is nil: reaching credential resolution is a test failure/panic.
			_, err := r.reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
			require.NoError(t, err)
			var got api.ToolCall
			require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(tc), &got))
			require.True(t, hasTrueCondition(&got, api.ToolCallConditionFailed))
			require.Nil(t, got.Status.Execution)
			require.Equal(t, "InvocationAdmissionDenied", conditions.Find(got.Status.Conditions, api.ToolCallConditionFailed).Reason)
			require.Zero(t, f.physicalGuestCreates)
		})
	}
}

func TestInvocationCleanupRequiresIndependentHostFactsAndSurfacesUncertainty(t *testing.T) {
	for _, omit := range []bool{true, false} {
		t.Run(fmt.Sprintf("missing-observation=%t", omit), func(t *testing.T) {
			ctx := context.Background()
			r, tc, c, f := invocationFixture(t)
			guardBinding11, err := r.resolveExecutionBinding(ctx, tc, c)
			guardBinding11.stop()
			require.NoError(t, err)
			f.cleanupReady = true
			f.omitObservation = omit
			if !omit {
				f.cleanupError = "host disk removal is uncertain"
			}
			done, err := r.reconcileInvocationCleanup(ctx, tc, "test")
			require.NoError(t, err)
			require.False(t, done)
			require.Nil(t, tc.Status.Execution.CleanupCompletedAt)
			if !omit {
				require.Equal(t, "uncertain", tc.Status.Execution.CleanupState)
				require.Equal(t, "host disk removal is uncertain", conditions.Find(tc.Status.Conditions, api.ToolCallConditionExecutionCleanupComplete).Message)
			}
		})
	}
}

type invocationFailStatusClient struct {
	client.Client
	fail func(*api.ToolCall) bool
}
type invocationFailStatusWriter struct {
	client.SubResourceWriter
	owner *invocationFailStatusClient
}

func (c *invocationFailStatusClient) Status() client.SubResourceWriter {
	return &invocationFailStatusWriter{SubResourceWriter: c.Client.Status(), owner: c}
}
func (w *invocationFailStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if tc, ok := obj.(*api.ToolCall); ok && w.owner.fail != nil && w.owner.fail(tc) {
		w.owner.fail = nil
		return fmt.Errorf("injected status write failure")
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func TestInvocationFailedHandlePersistenceReplaysIntentWithoutSecondGuest(t *testing.T) {
	ctx := context.Background()
	r, tc, c, f := invocationFixture(t)
	underlying := r.Client
	r.Client = &invocationFailStatusClient{Client: underlying, fail: func(tc *api.ToolCall) bool { return tc.Status.Execution != nil && tc.Status.Execution.Sandbox != nil }}
	guardBinding12, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding12.stop()
	require.ErrorContains(t, err, "injected status write failure")
	var durable api.ToolCall
	require.NoError(t, underlying.Get(ctx, client.ObjectKeyFromObject(tc), &durable))
	require.NotNil(t, durable.Status.Execution)
	require.Nil(t, durable.Status.Execution.Sandbox)
	attempt := durable.Status.Execution.AttemptID
	restarted := *r
	restarted.Client = underlying
	b, err := restarted.resolveExecutionBinding(ctx, &durable, c)
	b.stop()
	require.NoError(t, err)
	require.Equal(t, attempt, durable.Status.Execution.AttemptID)
	require.Equal(t, f.handle, b.handle)
	require.Equal(t, 1, f.physicalGuestCreates)
}

func TestInvocationLostCompletionStatusNeverReplaysDispatch(t *testing.T) {
	ctx := context.Background()
	r, tc, f := invocationPipelineFixture(t, api.ToolCallModeSync)
	binder := execfake.New()
	binder.Program("default/guest:sandbox", execfake.Response{ExitCode: 0})
	f.executor = binder.For("default", "guest", "sandbox")
	underlying := r.Client
	r.Client = &invocationFailStatusClient{Client: underlying, fail: func(tc *api.ToolCall) bool {
		return tc.Status.Execution != nil && tc.Status.Execution.DispatchState == dispatchCompleted
	}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	_, err := r.reconcile(ctx, req)
	require.ErrorContains(t, err, "injected status write failure")
	require.Len(t, binder.Calls(), 1)
	restarted := *r
	restarted.Client = underlying
	_, err = restarted.reconcile(ctx, req)
	require.NoError(t, err)
	var got api.ToolCall
	require.NoError(t, underlying.Get(ctx, req.NamespacedName, &got))
	require.Equal(t, dispatchIndeterminate, got.Status.Execution.DispatchState)
	require.Len(t, binder.Calls(), 1)
	require.Equal(t, 1, f.physicalGuestCreates)
	require.True(t, f.revoked)
	require.False(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
}

func TestInvocationCleanupFencesAnAttemptThatNeverProvisioned(t *testing.T) {
	ctx := context.Background()
	r, tc, _, f := invocationFixture(t)
	tc.Status.Execution = &api.InvocationExecutionStatus{SandboxKind: "invocation-test", AttemptID: "reserved-attempt", OwnerUID: "uid-1", PolicyDigest: "frozen-policy", AbsoluteDeadline: metav1.NewTime(time.Now().Add(time.Minute)), DispatchState: dispatchPending}
	require.NoError(t, r.Client.Status().Update(ctx, tc))
	_, err := r.reconcileInvocationCleanup(ctx, tc, "deleted before provider call")
	require.NoError(t, err)
	require.True(t, f.revoked)
	require.Zero(t, f.physicalGuestCreates)
	require.Empty(t, f.ensureHandles)
	require.NotNil(t, tc.Status.Execution.Sandbox)
	// Late provisioning reaches the same logical identity and is tombstoned.
	_, err = f.EnsureInvocation(ctx, sandboxkinds.InvocationRequest{ToolCallUID: tc.UID, OwnerUID: "uid-1", AttemptID: "reserved-attempt", PolicyDigest: "frozen-policy"})
	require.ErrorContains(t, err, "tombstoned")
	require.Zero(t, f.physicalGuestCreates)
}

func TestInvocationPollingDoesNotRewriteUnchangedStatus(t *testing.T) {
	ctx := context.Background()
	r, tc, c, f := invocationFixture(t)
	f.pending = true
	guardBinding14, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding14.stop()
	require.ErrorIs(t, err, sandboxkinds.ErrPreconditionPending)
	before := tc.ResourceVersion
	guardBinding15, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding15.stop()
	require.ErrorIs(t, err, sandboxkinds.ErrPreconditionPending)
	require.Equal(t, before, tc.ResourceVersion, "unchanged boot status must not enqueue an immediate self-reconcile")
	_, err = r.reconcileInvocationCleanup(ctx, tc, "stop")
	require.NoError(t, err)
	before = tc.ResourceVersion
	_, err = r.reconcileInvocationCleanup(ctx, tc, "stop")
	require.NoError(t, err)
	require.Equal(t, before, tc.ResourceVersion, "unchanged host observations must poll, not generate a hot update loop")
}

func TestInvocationDeletionRecordsCancellationWhileCleanupRemainsPending(t *testing.T) {
	ctx := context.Background()
	r, tc, c, _ := invocationFixture(t)
	guardBinding16, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding16.stop()
	require.NoError(t, err)
	require.NoError(t, r.Client.Delete(ctx, tc))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	_, err = r.reconcile(ctx, req)
	require.NoError(t, err)
	var got api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.True(t, hasTrueCondition(&got, api.ToolCallConditionCanceled))
	require.Nil(t, got.Status.Execution.CleanupCompletedAt)
	require.Contains(t, got.Finalizers, api.FinalizerToolCall)
}

func TestInvocationCleanupDoesNotDependOnExecutionTransferSupport(t *testing.T) {
	ctx := context.Background()
	r, tc, c, f := invocationFixture(t)
	guardBinding17, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding17.stop()
	require.NoError(t, err)
	// An upgraded/misconfigured runtime may cease admitting executions while
	// retaining recovery/revocation/teardown; that must not prevent reaping.
	r.Runtimes["invocation-test"] = struct {
		sandboxkinds.Runtime
		sandboxkinds.InvocationRuntime
		sandboxkinds.RevocableRuntime
	}{Runtime: f, InvocationRuntime: f, RevocableRuntime: f}
	done, err := r.reconcileInvocationCleanup(ctx, tc, "cleanup after runtime change")
	require.NoError(t, err)
	require.False(t, done)
	require.True(t, f.revoked)
	require.Len(t, f.teardownHandles, 1)
}

func TestInvocationAcceptedPolicyChangesAfterIntentCannotDispatch(t *testing.T) {
	ctx := context.Background()
	r, tc, f := invocationPipelineFixture(t, api.ToolCallModeSync)
	f.pending = true
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	_, err := r.reconcile(ctx, req)
	require.NoError(t, err)
	var before api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &before))
	require.NotNil(t, before.Status.Execution)
	var policy api.SpiceboxToolspec
	require.NoError(t, r.Client.Get(ctx, client.ObjectKey{Name: "invocation-echo"}, &policy))
	policy.Spec.Intent = "changed accepted execution policy"
	require.NoError(t, r.Client.Update(ctx, &policy))
	f.pending = false
	_, err = r.reconcile(ctx, req)
	require.NoError(t, err)
	var got api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.True(t, hasTrueCondition(&got, api.ToolCallConditionFailed), "changed accepted policy must be refused before dispatch")
	require.Empty(t, f.execHandles, "a changed policy cannot acquire the dispatch transport")
	require.Equal(t, before.Status.Execution.AttemptID, got.Status.Execution.AttemptID)
	require.Equal(t, 1, f.physicalGuestCreates)
	require.True(t, f.revoked)
}

func TestInvocationIntentCarriesAndFreezesResolvedToolchains(t *testing.T) {
	ctx := context.Background()
	r, tc, c, f := invocationFixture(t)
	c.session.Status.ResolvedToolchains = []api.ToolchainMount{{Name: "synthetic-tools", SourceKind: "image", Image: "demo.invalid/toolchain@sha256:one", Prefix: "/tools"}}
	c.session.Status.ToolchainSetDigest = "synthetic-frozen-set"
	require.NoError(t, r.Client.Status().Update(ctx, c.session))
	guardBinding18, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding18.stop()
	require.NoError(t, err)
	require.Equal(t, "synthetic-frozen-set", f.request.Session.Status.ToolchainSetDigest)
	require.Equal(t, "demo.invalid/toolchain@sha256:one", f.request.Session.Status.ResolvedToolchains[0].Image)
	c.session.Status.ResolvedToolchains[0].Image = "demo.invalid/toolchain@sha256:two"
	guardBinding19, err := r.resolveExecutionBinding(ctx, tc, c)
	guardBinding19.stop()
	require.ErrorContains(t, err, "parameters changed")
	require.Equal(t, 1, f.physicalGuestCreates)
}

func TestInvocationPlainEnvWarningDoesNotDrivePendingStatusLoop(t *testing.T) {
	ctx := context.Background()
	r, tc, f := invocationPipelineFixture(t, api.ToolCallModeSync)
	f.pending = true
	tc.Spec.Env = map[string]string{"MODE": "abcdefghijklmnopqrstuvwxyz0123456789"}
	require.NoError(t, r.Client.Update(ctx, tc))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	_, err := r.reconcile(ctx, req)
	require.NoError(t, err)
	var before api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &before))
	require.NotNil(t, before.Status.Execution, "ordinary env strings must remain admissible")
	require.True(t, hasTrueCondition(&before, api.ToolCallConditionEnvHighEntropy))
	_, err = r.reconcile(ctx, req)
	require.NoError(t, err)
	var after api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &after))
	require.Equal(t, before.ResourceVersion, after.ResourceVersion, "unchanged warning must not turn pending boot into an immediate update loop")
}

// The fake API client otherwise accepts expired contexts, unlike a real API
// request. Enforce that boundary and optionally inject one completed-write
// conflict to prove transfer isn't repeated by status retries.
type invocationResultStatusClient struct {
	client.Client
	conflictCompleted bool
}
type invocationResultStatusWriter struct {
	client.SubResourceWriter
	owner *invocationResultStatusClient
}

func (c *invocationResultStatusClient) Status() client.SubResourceWriter {
	return &invocationResultStatusWriter{SubResourceWriter: c.Client.Status(), owner: c}
}
func (w *invocationResultStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tc, ok := obj.(*api.ToolCall); ok && tc.Status.Execution != nil && tc.Status.Execution.DispatchState == dispatchCompleted && w.owner.conflictCompleted {
		w.owner.conflictCompleted = false
		return apierrors.NewConflict(schema.GroupResource{Group: api.SchemeBuilder.GroupVersion.Group, Resource: "toolcalls"}, tc.Name, fmt.Errorf("injected status conflict"))
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

type invocationHarvestFailureRuntime struct {
	*invocationRuntime
	waitForTimeout bool
}

func (f *invocationHarvestFailureRuntime) GetFile(ctx context.Context, h sandboxkinds.Handle, path string) ([]byte, error) {
	if _, err := f.invocationRuntime.GetFile(ctx, h, path); err != nil {
		return nil, err
	}
	if f.waitForTimeout {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, context.DeadlineExceeded
}

func TestInvocationStreamHarvestFailurePreservesKnownProcessResult(t *testing.T) {
	for _, test := range []struct {
		name              string
		timeout, conflict bool
	}{
		{name: "transfer exhausts its deadline", timeout: true},
		{name: "transfer error followed by status conflict", conflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := log.IntoContext(context.Background(), logr.Discard())
			r, tc, f := invocationPipelineFixture(t, api.ToolCallModeStream)
			r.Client = &invocationResultStatusClient{Client: r.Client, conflictCompleted: test.conflict}
			r.Runtimes["invocation-test"] = &invocationHarvestFailureRuntime{invocationRuntime: f, waitForTimeout: test.timeout}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
			_, err := r.reconcile(ctx, req)
			require.NoError(t, err)
			require.Eventually(t, func() bool { return !r.Registry.Has(tc.Namespace, tc.Name) }, 45*time.Second, 10*time.Millisecond, "stream watcher must finish after bounded harvest")
			var got api.ToolCall
			require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
			require.Equal(t, dispatchCompleted, got.Status.Execution.DispatchState, "best-effort transfer failure must not discard a known process result")
			require.NotNil(t, got.Status.ExitCode)
			require.Zero(t, *got.Status.ExitCode)
			require.False(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded), "host cleanup is still required")
			f.mu.Lock()
			harvests := len(f.harvestHandles)
			f.cleanupReady = true
			f.mu.Unlock()
			require.Equal(t, 1, harvests, "status conflict retries must reuse the one harvest result")
			_, err = r.reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
			require.True(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
			require.NotNil(t, got.Status.Execution.CleanupCompletedAt)
		})
	}
}

// Pending host cleanup must remain cached and finalized; only physical absence
// and storage cleanup permit the terminal call to leave the operator cache.
func TestTerminalInvocationRetiresOnlyAfterHostCleanup(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, provider := invocationFixture(t)
	_, err := r.resolveExecutionBinding(ctx, tc, resolved)
	require.NoError(t, err)
	r.setFailed(tc, "TestTerminal", "terminal execution still needs cleanup")
	require.NoError(t, r.persistInvocationStatus(ctx, tc))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	var pending api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &pending))
	require.Contains(t, pending.Finalizers, api.FinalizerToolCall)
	require.Empty(t, pending.Labels[api.LabelToolCallRetired])
	provider.cleanupReady = true
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	var complete api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &complete))
	require.NotNil(t, complete.Status.Execution.CleanupCompletedAt)
	require.Equal(t, "true", complete.Labels[api.LabelToolCallRetired])
	require.NotContains(t, complete.Finalizers, api.FinalizerToolCall)
	require.False(t, CacheSelector().Matches(labels.Set(complete.Labels)))
}
