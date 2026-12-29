//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/toolcall"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/test/e2e"
	"github.com/authzed/openagentprimitives/test/e2e/threadrun"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDesktopVMHoldStatusWaitsForPhysicalProofAndCleanup(t *testing.T) {
	dir := "bronzethread/testdata/desktop-vm-invocation"
	bundle := threadrun.Load(t, dir)
	bundle.AgentDir = dir + "/manifests"
	var backend *e2e.DesktopVMFixture
	h := threadrun.RunWithOptions(t, dir, bundle, func(o *e2e.Options) {
		o.ConfigureToolCallController = func(r *toolcall.Reconciler) { backend = e2e.ConfigureDesktopVMFixture(t, r) }
	})
	require.NotNil(t, backend)
	ctx := context.Background()
	var sessions api.AgentSessionList
	require.NoError(t, h.K8s.List(ctx, &sessions, client.InNamespace("default")))
	require.Len(t, sessions.Items, 1)
	owner := sessions.Items[0]
	require.NotEmpty(t, owner.Status.BundleSessions)
	entered, release, confirmed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var hook, releaseOnce, confirmOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }); confirmOnce.Do(func() { close(confirmed) }) })
	backend.Confirm = confirmed
	backend.Before = func(at string) {
		if at == "execute" {
			hook.Do(func() { close(entered); <-release })
		}
	}
	backend.SetCleanupError(fmt.Errorf("synthetic owned disk cleanup uncertain"))
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: "status-proof-call", Namespace: owner.Namespace, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: owner.Name, UID: owner.UID}}}, Spec: api.ToolCallSpec{Session: owner.Status.BundleSessions[0].SpiceboxSessionName, Tool: "offline-report", Args: []string{"run"}, Timeout: metav1.Duration{Duration: time.Minute}, CaptureOutputs: []string{"/work/result.html"}}}
	require.NoError(t, h.K8s.Create(ctx, tc))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("manual invocation did not enter real bridge")
	}
	hold := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "physical-proof-hold", Namespace: owner.Namespace}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Name: owner.Name, Namespace: owner.Namespace}, Reason: "synthetic operator containment test", Source: "manual"}}
	require.NoError(t, h.K8s.Create(ctx, hold))
	require.Eventually(t, func() bool {
		return h.K8s.Get(ctx, client.ObjectKeyFromObject(hold), hold) == nil && strings.Contains(hold.Status.Containment, "waiting for host-confirmed invocation termination")
	}, 4*time.Second, 10*time.Millisecond, "actual AgentSession hold producer must persist pending containment")
	require.NoError(t, h.K8s.Get(ctx, client.ObjectKeyFromObject(tc), tc))
	require.NotNil(t, tc.Status.Execution)
	require.NotNil(t, tc.Status.Execution.Sandbox)
	handle := sandboxkinds.HandleFromStatus(tc.Status.Execution.Sandbox)
	require.Eventually(t, func() bool {
		st, err := backend.Runtime.Status(ctx, handle)
		return err == nil && st.Invocation != nil && st.Invocation.RevokedAt != nil
	}, 4*time.Second, 10*time.Millisecond)
	st, err := backend.Runtime.Status(ctx, handle)
	require.NoError(t, err)
	assert.Nil(t, st.Invocation.TerminatedAt, "revoke acknowledgment cannot claim physical proof")
	require.NoError(t, h.K8s.Get(ctx, client.ObjectKeyFromObject(hold), hold))
	assert.Contains(t, hold.Status.Containment, "waiting for host-confirmed invocation termination")
	confirmOnce.Do(func() { close(confirmed) })
	releaseOnce.Do(func() { close(release) })
	require.Eventually(t, func() bool {
		return h.K8s.Get(ctx, client.ObjectKeyFromObject(tc), tc) == nil && tc.Status.Execution.TerminatedAt != nil && tc.Status.Execution.CleanupState == "uncertain"
	}, 8*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		return h.K8s.Get(ctx, client.ObjectKeyFromObject(hold), hold) == nil && strings.Contains(hold.Status.Containment, "cleanup uncertain") && !strings.Contains(hold.Status.Containment, "waiting for host-confirmed invocation termination")
	}, 8*time.Second, 20*time.Millisecond)
	assert.Contains(t, hold.Status.Containment, "admissions remain closed")
	assert.NotContains(t, hold.Status.Containment, "waiting for host-confirmed invocation termination")
	require.NoError(t, h.K8s.Get(ctx, client.ObjectKeyFromObject(&owner), &owner))
	assert.Equal(t, api.AgentSessionPhaseHeld, owner.Status.Phase)
	assert.Nil(t, tc.Status.Execution.CleanupCompletedAt)
	backend.SetCleanupError(nil)
	require.Eventually(t, func() bool {
		return h.K8s.Get(ctx, client.ObjectKeyFromObject(tc), tc) == nil && tc.Status.Execution.CleanupCompletedAt != nil
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		return h.K8s.Get(ctx, client.ObjectKeyFromObject(hold), hold) == nil && !strings.Contains(hold.Status.Containment, "cleanup uncertain") && !strings.Contains(hold.Status.Containment, "waiting for host-confirmed")
	}, 8*time.Second, 20*time.Millisecond)
	assert.Equal(t, api.SessionHoldPhaseActive, hold.Status.Phase, "completed destruction never releases the human hold")
}
