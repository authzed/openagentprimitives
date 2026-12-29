//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"encoding/json"
	"errors"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"strings"
	"testing"
)

func TestInvocationFailurePersistsDiagnosticsBeforeReturning(t *testing.T) {
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: "native-call-0"}}
	tc.Status.Conditions = []metav1.Condition{{Type: api.ToolCallConditionFailed, Status: metav1.ConditionTrue, Reason: "SandboxUnresolved", Message: "connection refused"}}
	evidence := &invocationEvidence{Name: tc.Name}
	persisted := false
	err := observeInvocationStatus(tc, evidence, func() error { persisted = true; return nil })
	require.Error(t, err)
	require.True(t, persisted, "actual terminal branch must persist observed diagnostics before return/cleanup")
}

func TestInvocationDiagnosticsAreBoundedRedactedAndPreserveMilestones(t *testing.T) {
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: "native-call-0"}}
	tc.Status.Execution = &api.InvocationExecutionStatus{AttemptID: "attempt", SandboxKind: "desktop-vm", DispatchState: "pending"}
	tc.Status.Conditions = []metav1.Condition{{Type: api.ToolCallConditionFailed, Status: metav1.ConditionTrue, Reason: "SandboxUnresolved", Message: `Post "https://guest:5053/path?signature=hidden": dial tcp 192.168.64.12:5053: connect: connection refused`}, {Type: "Extra", Message: "Authorization: Bearer private-value\nsecret=private-other\n-----BEGIN PRIVATE KEY-----\nhidden-key\n-----END PRIVATE KEY-----"}, {Type: "Large", Message: strings.Repeat("x", 40000)}}
	for i := 0; i < 20; i++ {
		tc.Status.Conditions = append(tc.Status.Conditions, metav1.Condition{Type: "Extra", Message: strings.Repeat("z", 4000)})
	}
	evidence := &invocationEvidence{Name: tc.Name}
	called := false
	err := observeInvocationStatus(tc, evidence, func() error {
		called = true
		require.Equal(t, "attempt", evidence.APIObservation.AttemptID)
		require.Equal(t, "desktop-vm", evidence.APIObservation.SandboxKind)
		require.Equal(t, "pending", evidence.APIObservation.DispatchState)
		require.Equal(t, "SandboxUnresolved", evidence.APIObservation.Conditions[0].Reason)
		require.Contains(t, evidence.APIObservation.Conditions[0].Message, "connection refused")
		require.Len(t, evidence.APIObservation.Conditions, 8)
		require.True(t, evidence.APIObservation.ConditionsTruncated)
		data, e := json.Marshal(evidence)
		require.NoError(t, e)
		require.Less(t, len(data), 20<<10)
		for _, private := range []string{"https://", "signature=hidden", "private-value", "private-other", "hidden-key"} {
			require.NotContains(t, string(data), private)
		}
		return nil
	})
	require.True(t, called)
	require.Error(t, err)
}

func TestInvocationDiagnosticPersistenceFailureIsNotHiddenByTerminalFailure(t *testing.T) {
	tc := &api.ToolCall{}
	tc.Status.Conditions = []metav1.Condition{{Type: api.ToolCallConditionFailed, Status: metav1.ConditionTrue}}
	err := observeInvocationStatus(tc, &invocationEvidence{}, func() error { return errors.New("write failed") })
	require.ErrorContains(t, err, "persist ToolCall diagnostics: write failed")
}

func TestInvocationObservationPreservesSafeGrantTimeDiagnostics(t *testing.T) {
	message := "Desktop bridge: invalid grant times: reason=future-issued issuedAt=2026-10-31T01:22:17.123456789Z expiresAt=2026-10-31T01:22:27.123456789Z acceptanceWall=2026-10-31T01:22:17.023456789Z signedLifetimeNs=10000000000 challengeElapsedNs=20000000"
	tc := &api.ToolCall{}
	tc.Status.Conditions = []metav1.Condition{{Type: api.ToolCallConditionFailed, Status: metav1.ConditionTrue, Reason: "SandboxUnresolved", Message: message}}
	evidence := &invocationEvidence{}
	require.Error(t, observeInvocationStatus(tc, evidence, func() error {
		require.Equal(t, message, evidence.APIObservation.Conditions[0].Message)
		data, err := json.Marshal(evidence)
		require.NoError(t, err)
		require.Contains(t, string(data), message)
		return nil
	}))
}

func TestInvocationObservationCopiesSyncCompletion(t *testing.T) {
	tc := adminStopSyncLocalStop()
	evidence := &invocationEvidence{}
	require.NoError(t, persistInvocationStatus(tc, evidence, func() error { return nil }))
	require.Equal(t, "sync", evidence.APIObservation.Mode)
	require.EqualValues(t, -1, *evidence.APIObservation.ExitCode)
	require.Equal(t, "1970-01-01T00:02:03Z", evidence.APIObservation.FinishedAt)
	*tc.Status.ExitCode = 7
	require.EqualValues(t, -1, *evidence.APIObservation.ExitCode, "observation must not alias mutable API object")
	require.NoError(t, persistInvocationStatus(&api.ToolCall{}, evidence, func() error { return nil }))
	require.Nil(t, evidence.APIObservation.ExitCode)
	require.Empty(t, evidence.APIObservation.FinishedAt)
	require.Empty(t, evidence.APIObservation.Mode)
}
