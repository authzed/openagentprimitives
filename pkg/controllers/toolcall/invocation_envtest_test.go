//go:build integration

package toolcall

import (
	"context"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/controllers/sessionhold"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
)

// The API server is real; the provider is the durable host boundary double.
// These tests exercise status subresources/finalizers across fresh controller
// instances, including the time gap between process completion and host cleanup.
func invocationEnvFixture(t *testing.T) (*Reconciler, *api.ToolCall, *resolvedCall, *invocationRuntime) {
	t.Helper()
	ctx := context.Background()
	env := testenv.Shared(t)
	r, tc, resolved, f := invocationFixture(t)
	parent := &api.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "invocation-parent", Namespace: "default"}, Spec: api.AgentSessionSpec{Class: "demo", Prompt: api.PromptSource{Inline: "synthetic invocation lifecycle test"}}}
	require.NoError(t, env.Client.Create(ctx, parent))
	bundle := resolved.session
	status := bundle.Status.DeepCopy()
	for i := range status.Conditions {
		status.Conditions[i].Reason = "FixtureReady"
		status.Conditions[i].LastTransitionTime = metav1.Now()
	}
	bundle.Name = "invocation-bundle"
	bundle.UID = ""
	bundle.ResourceVersion = ""
	bundle.Spec.Class = "demo"
	bundle.Labels[agentSessionLabel] = parent.Name
	bundle.OwnerReferences = []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: parent.Name, UID: parent.UID}}
	require.NoError(t, env.Client.Create(ctx, bundle))
	bundle.Status = *status
	require.NoError(t, env.Client.Status().Update(ctx, bundle))
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(bundle), bundle))
	resolved.tool = bundle.Status.ResolvedClass.Tools[0]
	tc.Name = "invocation-call"
	tc.UID = ""
	tc.ResourceVersion = ""
	tc.Spec.Session = bundle.Name
	tc.OwnerReferences = []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: parent.Name, UID: parent.UID}}
	require.NoError(t, env.Client.Create(ctx, tc))
	r.Client = env.Client
	r.APIReader = env.Client
	configureExecutionAuthority(t, r, f)
	return r, tc, resolved, f
}

func TestInvocationEnvtestDeletionDuringProvisioningKeepsFinalizerUntilDestruction(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, f := invocationEnvFixture(t)
	f.pending = true
	guardBinding1, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding1.stop()
	require.ErrorIs(t, err, sandboxkinds.ErrPreconditionPending)
	require.NoError(t, r.Client.Delete(ctx, tc))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	res, err := r.reconcile(ctx, req)
	require.NoError(t, err)
	require.Positive(t, res.RequeueAfter)
	var got api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.Contains(t, got.Finalizers, api.FinalizerToolCall)
	require.Nil(t, got.Status.Execution.CleanupCompletedAt)
	require.False(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
	require.True(t, f.revoked)
	f.cleanupReady = true
	_, err = r.reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(r.Client.Get(ctx, req.NamespacedName, &got)))
	require.Equal(t, 1, f.physicalGuestCreates)
}

func TestInvocationEnvtestHoldDuringBootNeverResumesAttempt(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, f := invocationEnvFixture(t)
	f.pending = true
	guardBinding2, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding2.stop()
	require.ErrorIs(t, err, sandboxkinds.ErrPreconditionPending)
	hold := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "boot-hold", Namespace: tc.Namespace}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Namespace: tc.Namespace, Name: "invocation-parent"}, Reason: "synthetic hold", Source: "manual"}}
	require.NoError(t, r.Client.Create(ctx, hold))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	_, err = r.reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, f.revoked)
	hold.Status.Phase = api.SessionHoldPhaseReleased
	require.NoError(t, r.Client.Status().Update(ctx, hold))
	// A fresh controller after release consumes the revoke latch, not a new guest.
	restarted := *r
	_, err = restarted.reconcile(ctx, req)
	require.NoError(t, err)
	var got api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.False(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
	require.Nil(t, got.Status.Execution.CleanupCompletedAt)
	require.Contains(t, got.Finalizers, api.FinalizerToolCall)
	require.Equal(t, 1, f.physicalGuestCreates)
	f.cleanupReady = true
	_, err = restarted.reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.NotNil(t, got.Status.Execution.CleanupCompletedAt)
}

func TestInvocationEnvtestTerminalCallStillReapsAfterRestart(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, f := invocationEnvFixture(t)
	guardBinding3, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding3.stop()
	require.NoError(t, err)
	r.setFailed(tc, "SyntheticFailure", "process result already terminal")
	require.NoError(t, r.Client.Status().Update(ctx, tc))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	restarted := *r
	res, err := restarted.reconcile(ctx, req)
	require.NoError(t, err)
	require.Positive(t, res.RequeueAfter)
	var got api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.True(t, f.revoked)
	require.Nil(t, got.Status.Execution.CleanupCompletedAt)
	require.Contains(t, got.Finalizers, api.FinalizerToolCall)
	f.cleanupReady = true
	_, err = restarted.reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.NotNil(t, got.Status.Execution.TerminatedAt)
	require.NotNil(t, got.Status.Execution.CleanupCompletedAt)
	require.Equal(t, 1, f.physicalGuestCreates)
}

func TestInvocationEnvtestLostDispatchResultIsIndeterminateAfterRestart(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, f := invocationEnvFixture(t)
	guardBinding4, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding4.stop()
	require.NoError(t, err)
	require.NoError(t, r.markInvocationDispatched(ctx, tc))
	restarted := *r
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)}
	_, err = restarted.reconcile(ctx, req)
	require.NoError(t, err)
	var got api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.Equal(t, dispatchIndeterminate, got.Status.Execution.DispatchState)
	require.True(t, hasTrueCondition(&got, api.ToolCallConditionFailed))
	require.False(t, hasTrueCondition(&got, api.ToolCallConditionSucceeded))
	require.Nil(t, got.Status.Execution.CleanupCompletedAt)
	require.Equal(t, 1, f.physicalGuestCreates)
	f.cleanupReady = true
	_, err = restarted.reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.NotNil(t, got.Status.Execution.CleanupCompletedAt)
}

// This backend creates the attempt then remains inside provisioning until the
// controller's live-authority guard cancels it. It proves deletion is observed
// while the reconciler's worker is occupied, rather than only on a later poll.
type invocationBlockingBootRuntime struct {
	*invocationRuntime
	started chan struct{}
}

func (f *invocationBlockingBootRuntime) EnsureInvocation(ctx context.Context, req sandboxkinds.InvocationRequest) (sandboxkinds.Handle, error) {
	h, err := f.invocationRuntime.EnsureInvocation(ctx, req)
	if err != nil {
		return h, err
	}
	close(f.started)
	<-ctx.Done()
	return h, ctx.Err()
}

func TestInvocationEnvtestDeletionInterruptsBlockedProvisioning(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, f := invocationEnvFixture(t)
	blocking := &invocationBlockingBootRuntime{invocationRuntime: f, started: make(chan struct{})}
	r.Runtimes["invocation-test"] = blocking
	result := make(chan error, 1)
	go func() { binding, err := r.resolveExecutionBinding(ctx, tc, resolved); binding.stop(); result <- err }()
	select {
	case <-blocking.started:
	case <-time.After(5 * time.Second):
		t.Fatal("provisioning never started")
	}
	// Do not share tc with the goroutine while the API client decodes status.
	deleting := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: "invocation-call", Namespace: "default"}}
	require.NoError(t, r.Client.Delete(ctx, deleting))
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("deletion did not interrupt provisioning")
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deleting)}
	_, err := r.reconcile(ctx, req)
	require.NoError(t, err)
	var got api.ToolCall
	require.NoError(t, r.Client.Get(ctx, req.NamespacedName, &got))
	require.Contains(t, got.Finalizers, api.FinalizerToolCall)
	require.Nil(t, got.Status.Execution.CleanupCompletedAt)
	require.Equal(t, 1, f.physicalGuestCreates)
	f.cleanupReady = true
	_, err = r.reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(r.Client.Get(ctx, req.NamespacedName, &got)))
}

func TestInvocationEnvtestHoldReleasedBetweenRenewalsFencesQueuedAttempt(t *testing.T) {
	ctx := context.Background()
	r, tc, resolved, f := invocationEnvFixture(t)
	h := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "brief-hold", Namespace: tc.Namespace}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Namespace: tc.Namespace, Name: "invocation-parent"}, Source: "manual", Reason: "synthetic"}}
	require.NoError(t, r.Client.Create(ctx, h))
	h.Status.Phase = api.SessionHoldPhaseReleased
	h.Status.ReleaseNonce = "authorized-decision-nonce"
	require.NoError(t, r.Client.Status().Update(ctx, h))
	// A call created in the asynchronous decision/operator gap is also denied.
	gapCall := tc.DeepCopy()
	gapCall.Name = "release-gap-call"
	gapCall.UID = ""
	gapCall.ResourceVersion = ""
	gapCall.CreationTimestamp = metav1.Time{}
	gapCall.Status = api.ToolCallStatus{}
	require.NoError(t, r.Client.Create(ctx, gapCall))
	_, gapErr := r.invocationOwner(ctx, gapCall)
	require.Error(t, gapErr)
	guardBinding5, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding5.stop()
	require.Error(t, err)
	require.Zero(t, f.physicalGuestCreates)
	// Operator wall time deliberately lags API time, and no active-hold
	// reconciliation occurred. Only the server-authored witness may release.
	releaser := &sessionhold.Reconciler{Client: r.Client, APIReader: r.APIReader, Now: func() time.Time { return time.Now().Add(-time.Hour) }}
	_, err = releaser.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h)})
	require.NoError(t, err)
	require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(h), h))
	require.NotEmpty(t, h.Status.ReleaseNonce)
	require.NotEmpty(t, h.Status.ReleaseWitnessUID)
	require.Equal(t, "authorized-decision-nonce", h.Status.ReleaseNonce)
	_, gapErr = r.invocationOwner(ctx, gapCall)
	require.Error(t, gapErr, "gap call remains fenced after operator completion")
	guardBinding6, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding6.stop()
	require.Error(t, err, "old queued call must stay denied after the boundary completes")
	// Both API timestamps have second precision; a later second establishes a
	// genuinely post-release call rather than relying on ambiguous equality.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(2 * time.Second)))
	newer := tc.DeepCopy()
	newer.Name = "post-release-call"
	newer.UID = ""
	newer.ResourceVersion = ""
	newer.CreationTimestamp = metav1.Time{}
	newer.Status = api.ToolCallStatus{}
	require.NoError(t, r.Client.Create(ctx, newer))
	guardBinding7, err := r.resolveExecutionBinding(ctx, newer, resolved)
	guardBinding7.stop()
	require.NoError(t, err)
	require.Equal(t, 1, f.physicalGuestCreates)
	witness := executionlease.ReleaseWitness(h)
	require.NoError(t, r.Client.Delete(ctx, witness))
	_, err = r.invocationOwner(ctx, newer)
	require.Error(t, err, "missing witness must close even post-release admission")
}

func TestReleaseWitnessRejectsPrecreatedWrongIdentity(t *testing.T) {
	for _, tamper := range []string{"owner", "nonce"} {
		t.Run(tamper, func(t *testing.T) {
			ctx := context.Background()
			r, tc, _, _ := invocationEnvFixture(t)
			h := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "tampered-witness", Namespace: tc.Namespace}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Name: "invocation-parent", Namespace: tc.Namespace}, Reason: "synthetic", Source: "manual"}}
			require.NoError(t, r.Client.Create(ctx, h))
			h.Status.Phase = api.SessionHoldPhaseReleased
			h.Status.ReleaseNonce = "controller-issued-synthetic-nonce"
			require.NoError(t, r.Client.Status().Update(ctx, h))
			witness := executionlease.ReleaseWitness(h)
			if tamper == "owner" {
				witness.OwnerReferences[0].UID = "wrong-owner"
			} else {
				witness.Data["releaseNonce"] = "wrong-nonce"
			}
			require.NoError(t, r.Client.Create(ctx, witness))
			releaser := &sessionhold.Reconciler{Client: r.Client, APIReader: r.APIReader}
			_, err := releaser.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h)})
			require.Error(t, err)
			require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(h), h))
			require.Empty(t, h.Status.ReleaseWitnessUID)
			_, err = r.invocationOwner(ctx, tc)
			require.Error(t, err)
		})
	}
}
