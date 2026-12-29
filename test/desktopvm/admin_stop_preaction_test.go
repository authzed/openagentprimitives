//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func preActionJournal(t *testing.T) (string, *api.ToolCall, host.Record, func(host.Record)) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "execution-journal")
	require.NoError(t, os.Mkdir(dir, 0700))
	handle := host.Handle(strings.Repeat("a", 64))
	scope := executionlease.Scope{InstallationID: "installation", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
	r := host.Record{Version: 1, Scope: scope, Ownership: host.Ownership{Handle: handle, Token: "synthetic-private-ownership", Directory: filepath.Join(root, "execution-journal-guests", string(handle))}, State: host.State{Phase: host.Ready, Generation: 1}}
	binding, err := json.Marshal(struct {
		Handle host.Handle
		Scope  executionlease.Scope
	}{handle, scope})
	require.NoError(t, err)
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{UID: "call"}, Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{InstallationID: "installation", OwnerUID: "owner", AttemptID: "attempt", PolicyDigest: "policy", Sandbox: &api.SandboxHandle{Kind: "desktop-vm", Ref: base64.RawURLEncoding.EncodeToString(binding)}}}}
	write := func(r host.Record) {
		data, err := json.Marshal(r)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, string(handle)+".json"), data, 0600))
	}
	write(r)
	return root, tc, r, write
}

// Removing any guard flag or persisting after rejection loses the original cause.
func TestAdminStopPreActionPersistsEachRejectionBeforeReturning(t *testing.T) {
	for _, cause := range []string{"revoked", "gone", "failed", "error", "observation", "all", "healthy"} {
		t.Run(cause, func(t *testing.T) {
			root, tc, r, write := preActionJournal(t)
			switch cause {
			case "revoked":
				r.State.Revoked = true
			case "gone":
				r.State.Phase = host.Gone
			case "failed":
				r.State.Phase = host.Failed
			case "error":
				r.State.Error = "lease expired"
			case "observation":
				r.State.ObservationFailed = true
			case "all":
				r.State = host.State{Phase: host.Failed, Revoked: true, ObservationFailed: true, Error: "lease expired", Generation: 7}
			}
			at := time.Date(2026, 11, 3, 12, 0, 0, 123, time.FixedZone("offset", 3600))
			r.State.RevokedAt, r.State.TerminatedAt, r.State.CleanedAt = at, at.Add(time.Second), at.Add(2*time.Second)
			write(r)
			e := &adminStopEvidence{}
			var saved []byte
			persist := func() error { var err error; saved, err = json.Marshal(e); return err }
			_, ready, err := pollAdminStopPreAction(root, tc, e, persist, func() time.Time { return at })
			require.NotEmpty(t, saved)
			require.NotNil(t, e.PreActionHost)
			o := e.PreActionHost
			require.Equal(t, "2026-11-03T11:00:00.000000123Z", o.ObservedAt)
			require.Equal(t, "2026-11-03T11:00:00.000000123Z", o.RevokedAt)
			require.Equal(t, "2026-11-03T11:00:01.000000123Z", o.TerminatedAt)
			require.Equal(t, "2026-11-03T11:00:02.000000123Z", o.CleanedAt)
			require.Equal(t, cause == "revoked" || cause == "all", o.Rejection.Revoked)
			require.Equal(t, cause == "gone", o.Rejection.Gone)
			require.Equal(t, cause == "failed" || cause == "all", o.Rejection.Failed)
			require.Equal(t, cause == "error" || cause == "all", o.Rejection.Error)
			require.Equal(t, cause == "observation" || cause == "all", o.Rejection.ObservationFailed)
			require.Equal(t, r.State.Generation, o.Generation)
			if cause == "healthy" {
				require.NoError(t, err)
				require.True(t, ready)
				return
			}
			require.ErrorContains(t, err, "invocation ended before selected stop")
			require.False(t, ready)
			// Cleanup clears the original error; even another poll/persist must retain it.
			first := string(saved)
			r.State = host.State{Phase: host.Gone, Revoked: true, Generation: 99}
			write(r)
			_, ready, err = pollAdminStopPreAction(root, tc, e, persist, time.Now)
			require.Error(t, err)
			require.False(t, ready)
			require.Equal(t, first, string(saved))
		})
	}
}

func TestAdminStopPreActionBindingFailurePublishesNothing(t *testing.T) {
	for _, mutation := range []string{"pending", "binding", "scope", "ownership"} {
		t.Run(mutation, func(t *testing.T) {
			root, tc, r, write := preActionJournal(t)
			switch mutation {
			case "pending":
				tc.Status.Execution.Sandbox = nil
			case "binding":
				tc.Status.Execution.Sandbox.Ref = "unvalidated-identity"
			case "scope":
				r.Scope.AttemptID = "foreign-attempt"
			case "ownership":
				r.Ownership.Directory = "/foreign"
			}
			write(r)
			e := &adminStopEvidence{}
			persisted := false
			_, ready, err := pollAdminStopPreAction(root, tc, e, func() error { persisted = true; return nil }, time.Now)
			require.False(t, ready)
			if mutation == "pending" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.False(t, persisted)
			require.Nil(t, e.PreActionHost)
		})
	}
}

func TestAdminStopPreActionPersistenceFailureStopsGate(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(map[bool]string{false: "healthy", true: "rejecting"}[reject], func(t *testing.T) {
			root, tc, r, write := preActionJournal(t)
			r.State.Revoked = reject
			write(r)
			sentinel := errors.New("report unavailable")
			_, ready, err := pollAdminStopPreAction(root, tc, &adminStopEvidence{}, func() error { return sentinel }, time.Now)
			require.ErrorIs(t, err, sentinel)
			require.False(t, ready, "no marker/action gate may proceed without durable evidence")
		})
	}
}

func TestAdminStopPreActionDiagnosticsBoundedAndRedacted(t *testing.T) {
	for _, diagnostic := range []string{"token=synthetic-private-value", "https://example.invalid/?signed=synthetic-private-value", "-----BEGIN PRIVATE KEY-----\nsynthetic-private-value\n-----END PRIVATE KEY-----", strings.Repeat("x", 10000), strings.Repeat("line\n", 10000), "lease expired"} {
		t.Run(diagnostic[:min(len(diagnostic), 24)], func(t *testing.T) {
			root, tc, r, write := preActionJournal(t)
			r.State.Error = diagnostic
			r.State.Phase = host.Phase(strings.Repeat("unsafe-phase", 1000))
			write(r)
			e := &adminStopEvidence{}
			_, ready, err := pollAdminStopPreAction(root, tc, e, func() error { return nil }, time.Now)
			require.Error(t, err)
			require.False(t, ready)
			require.LessOrEqual(t, len(e.PreActionHost.Error), 256)
			if diagnostic == "lease expired" {
				require.Equal(t, diagnostic, e.PreActionHost.Error)
			}
			data, err := json.Marshal(e.PreActionHost)
			require.NoError(t, err)
			require.Less(t, len(data), 2048)
			for _, private := range []string{"synthetic-private", "example.invalid", "unsafe-phase", "Ownership", "Scope", "Token", "Grant", "Nonce"} {
				require.NotContains(t, string(data), private)
			}
		})
	}
}

func TestAdminStopPreActionHealthyObservationCanBecomeFirstRejection(t *testing.T) {
	root, tc, r, write := preActionJournal(t)
	e := &adminStopEvidence{}
	_, ready, err := pollAdminStopPreAction(root, tc, e, func() error { return nil }, time.Now)
	require.NoError(t, err)
	require.True(t, ready)
	require.Empty(t, e.PreActionHost.RevokedAt)
	require.Empty(t, e.PreActionHost.TerminatedAt)
	require.Empty(t, e.PreActionHost.CleanedAt)
	r.State.Error = "lease expired"
	r.State.Generation = 2
	write(r)
	_, ready, err = pollAdminStopPreAction(root, tc, e, func() error { return nil }, time.Now)
	require.ErrorContains(t, err, "invocation ended before selected stop")
	require.False(t, ready)
	require.Equal(t, "lease expired", e.PreActionHost.Error)
	require.Equal(t, uint64(2), e.PreActionHost.Generation)
	require.True(t, e.PreActionHost.Rejection.Error)
}

func TestAdminStopPreActionInvalidTimestampRemainsBounded(t *testing.T) {
	root, tc, _, _ := preActionJournal(t)
	e := &adminStopEvidence{}
	_, ready, err := pollAdminStopPreAction(root, tc, e, func() error { return nil }, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, "invalid", e.PreActionHost.ObservedAt)
}

func TestAdminStopPreActionRedactsKnownOpaqueSecrets(t *testing.T) {
	root, tc, r, write := preActionJournal(t)
	nonce := strings.Repeat("b", 64)
	tc.Spec.Stdin = nonce + "\n"
	// No sensitive label: the known opaque values must still never be reported.
	r.State.Error = r.Ownership.Token + " " + nonce
	write(r)
	e := &adminStopEvidence{}
	_, ready, err := pollAdminStopPreAction(root, tc, e, func() error { return nil }, time.Now)
	require.Error(t, err)
	require.False(t, ready)
	require.NotContains(t, e.PreActionHost.Error, r.Ownership.Token)
	require.NotContains(t, e.PreActionHost.Error, nonce)
}
