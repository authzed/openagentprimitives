package v1alpha1

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
	"time"
)

func TestInvocationLifetimeDefault(t *testing.T) {
	defaultLifetime := (SpiceboxClassSpec{}).EffectiveExecutionLifetime()
	require.Equal(t, SandboxLifetimeSession, defaultLifetime)
}

func TestInvocationStatusSerialization(t *testing.T) {
	wire := `{"status":{"execution":{"sandboxKind":"fake-invocation","attemptID":"attempt-1","ownerUID":"owner-1","policyDigest":"sha256:policy","absoluteDeadline":"2026-10-27T12:00:00Z","sandbox":{"kind":"fake-invocation","ref":"vm-1","prewarmed":true},"dispatchState":"Unknown","revocationState":"Revoked","cleanupState":"Pending","stopRequestedAt":"2026-10-27T11:59:00Z","revokedAt":"2026-10-27T11:59:01Z","terminatedAt":"2026-10-27T11:59:02Z","cleanupCompletedAt":"2026-10-27T11:59:03Z"},"exitCode":0}}`
	var call ToolCall
	require.NoError(t, json.Unmarshal([]byte(wire), &call))
	encoded, err := json.Marshal(call.DeepCopy())
	require.NoError(t, err)
	var expected, actual map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(wire), &expected))
	require.NoError(t, json.Unmarshal(encoded, &actual))
	require.JSONEq(t, string(expected["status"]), string(actual["status"]))
}

// Revocation acknowledgement and host-confirmed destruction are independently
// observable even when the tool process completed successfully.
func TestInvocationLifecycleConditionsSerialization(t *testing.T) {
	status := ToolCallStatus{Conditions: []metav1.Condition{
		{Type: ToolCallConditionExecutionRevoked, Status: metav1.ConditionTrue, Reason: "LatchPersisted", LastTransitionTime: metav1.NewTime(time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))},
		{Type: ToolCallConditionExecutionTerminated, Status: metav1.ConditionFalse, Reason: "ConfirmationPending", LastTransitionTime: metav1.NewTime(time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))},
		{Type: ToolCallConditionExecutionCleanupComplete, Status: metav1.ConditionFalse, Reason: "CleanupPending", LastTransitionTime: metav1.NewTime(time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))},
	}}
	data, err := json.Marshal(status)
	require.NoError(t, err)
	var got ToolCallStatus
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, []string{"ExecutionRevoked", "ExecutionTerminated", "ExecutionCleanupComplete"}, []string{got.Conditions[0].Type, got.Conditions[1].Type, got.Conditions[2].Type})
	require.Equal(t, metav1.ConditionTrue, got.Conditions[0].Status)
	require.Equal(t, metav1.ConditionFalse, got.Conditions[1].Status)
	require.Equal(t, metav1.ConditionFalse, got.Conditions[2].Status)
}
