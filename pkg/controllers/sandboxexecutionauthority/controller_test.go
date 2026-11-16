package sandboxexecutionauthority

import (
	"context"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestReleasedHoldFencesExistingLeases(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: "call", Namespace: "ns", UID: "call-uid"}, Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{OwnerUID: "owner"}}}
	lease := &api.SandboxExecutionLease{ObjectMeta: metav1.ObjectMeta{Name: "lease", Namespace: "install"}, Status: api.SandboxExecutionLeaseStatus{AuthorityGeneration: 3}, Spec: api.SandboxExecutionLeaseSpec{Scope: api.ExecutionScope{OwnerUID: "owner", ToolCallUID: "call-uid"}}}
	h := api.SessionHold{Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Name: "parent", Namespace: "ns"}}, Status: api.SessionHoldStatus{Phase: api.SessionHoldPhaseReleased}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(lease).WithObjects(tc, lease).Build()
	pending, err := FenceSession(context.Background(), c, c, &api.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "ns", UID: "owner"}}, []api.SessionHold{h})
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(lease), lease))
	require.True(t, lease.Status.Revoked)
	require.Greater(t, lease.Status.AuthorityGeneration, int64(3))
}
