package desktopvm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
	"github.com/stretchr/testify/require"
)

type stoppedHostProvider struct {
	cleanupErr      error
	reaps, cleanups int
}

func (*stoppedHostProvider) Open(context.Context, host.WorkerSpec) (host.SupervisorClient, error) {
	return nil, errors.New("synthetic fixture does not boot")
}
func (p *stoppedHostProvider) Reap(context.Context, host.Ownership) error { p.reaps++; return nil }
func (p *stoppedHostProvider) Cleanup(context.Context, host.Ownership) error {
	p.cleanups++
	return p.cleanupErr
}
func stoppedHostRuntime(t *testing.T, holdExec bool) (*Runtime, *host.Bridge, *host.Broker, *stoppedHostProvider, sandboxkinds.InvocationIdentity, chan struct{}, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	provider := &stoppedHostProvider{}
	broker, err := host.NewBroker(host.Config{Directory: filepath.Join(t.TempDir(), "journal"), InstallationID: "installation", PublicKey: pub, Provider: provider, Limits: host.Limits{MaxRecords: 8, MaxQueued: 1, CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30, OutputBytes: 1024, FileBytes: 1024, Files: 2, MaxDuration: time.Minute}})
	require.NoError(t, err)
	t.Cleanup(func() { provider.cleanupErr = nil; require.NoError(t, broker.Close()) })
	identity, err := host.NewBridgeIdentity()
	require.NoError(t, err)
	authority, err := host.NewBridgeAuthority("installation", identity)
	require.NoError(t, err)
	bridge, err := host.NewBridge(host.BridgeConfig{Broker: broker, Authority: authority, Profile: host.Profile{ManifestSHA256: strings.Repeat("a", 64)}})
	require.NoError(t, err)
	entered := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if holdExec && r.URL.Path == "/exec" {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Logf("fixture body canceled: %v", err)
				return
			}
			entered <- struct{}{}
			<-r.Context().Done()
			return
		}
		bridge.ServeHTTP(w, r)
	}))
	server.TLS = authority.TLSConfig()
	server.StartTLS()
	t.Cleanup(server.Close)
	cfg, err := identity.ClientTLSConfig()
	require.NoError(t, err)
	c, err := host.NewBridgeClient(server.URL, cfg)
	require.NoError(t, err)
	runtime, err := NewRuntime(Config{InstallationID: "installation", Client: c, FileBytes: 1024})
	require.NoError(t, err)
	return runtime, bridge, broker, provider, sandboxkinds.InvocationIdentity{OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}, entered, server.URL
}
func TestStoppedHostRuntimeBoundAndLostHandleObserveOnlyHostEvidence(t *testing.T) {
	runtime, bridge, broker, provider, id, _, _ := stoppedHostRuntime(t, false)
	ctx := context.Background()
	bound, err := runtime.RecoverInvocation(ctx, id)
	require.NoError(t, err)
	bridge.BeginLocalStop()
	require.NoError(t, bridge.CompleteLocalStop(ctx))
	require.NoError(t, bridge.PublishCleanupOnly())
	ref, err := runtime.handle(bound)
	require.NoError(t, err)
	evidence, err := broker.Status(ctx, ref.Handle)
	require.NoError(t, err)
	for _, lost := range []bool{false, true} {
		h := bound
		if lost {
			h, err = runtime.RecoverInvocation(ctx, id)
			require.NoError(t, err)
			require.Equal(t, bound, h)
		}
		require.NoError(t, runtime.Revoke(ctx, h, sandboxkinds.RevocationRequest{OwnerUID: id.OwnerUID, AttemptID: id.AttemptID, AuthorityGeneration: 3}))
		require.NoError(t, runtime.Teardown(ctx, h))
		st, err := runtime.Status(ctx, h)
		require.NoError(t, err)
		require.Equal(t, sandboxkinds.PhaseGone, st.Phase)
		require.NotNil(t, st.Invocation)
		// st crossed the bridge as JSON, so compare instants: the decoded
		// location depends on the host's time zone.
		require.WithinDuration(t, evidence.RevokedAt, *st.Invocation.RevokedAt, 0)
		require.WithinDuration(t, evidence.TerminatedAt, *st.Invocation.TerminatedAt, 0)
		require.WithinDuration(t, evidence.CleanedAt, *st.Invocation.CleanupCompletedAt, 0)
	}
	reaps, cleanups := provider.reaps, provider.cleanups
	id.ToolCallUID = "refused-new-call"
	_, err = runtime.RecoverInvocation(ctx, id)
	require.EqualError(t, err, "Desktop bridge: unknown recovery denied by local stop")
	require.Equal(t, reaps, provider.reaps)
	require.Equal(t, cleanups, provider.cleanups)
	unknown := ref
	unknown.Handle = host.Handle(strings.Repeat("f", 64))
	missing, err := makeHandle(unknown.Handle, unknown.Scope)
	require.NoError(t, err)
	st, err := runtime.Status(ctx, missing)
	require.Error(t, err)
	require.Nil(t, st.Invocation)
}
func TestStoppedHostRuntimeDoesNotInventCleanupAfterFailure(t *testing.T) {
	runtime, bridge, _, provider, id, _, _ := stoppedHostRuntime(t, false)
	h, err := runtime.RecoverInvocation(context.Background(), id)
	require.NoError(t, err)
	provider.cleanupErr = errors.New("cleanup uncertainty")
	bridge.BeginLocalStop()
	require.Error(t, bridge.CompleteLocalStop(context.Background()))
	// Host policy would fully revoke on failure. It cannot emit cleanup evidence.
	require.NoError(t, bridge.RevokeInstallation(context.Background(), "cleanup failed"))
	st, err := runtime.Status(context.Background(), h)
	require.Error(t, err)
	require.Nil(t, st.Invocation)
}
func TestStoppedHostUnchangedRuntimeDiagnosticForms(t *testing.T) {
	for _, cancelBeforeHeaders := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelBeforeHeaders), func(t *testing.T) {
			runtime, bridge, _, _, id, entered, endpoint := stoppedHostRuntime(t, cancelBeforeHeaders)
			h, err := runtime.RecoverInvocation(context.Background(), id)
			require.NoError(t, err)
			bridge.BeginLocalStop()
			require.NoError(t, bridge.CompleteLocalStop(context.Background()))
			require.NoError(t, bridge.PublishCleanupOnly())
			executor, err := runtime.Executor(h)
			require.NoError(t, err)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() {
				result, err := executor.Exec(ctx, toolsexec.Request{Command: []string{"unused"}})
				if result.ExitCode != -1 {
					done <- fmt.Errorf("unexpected exit %d", result.ExitCode)
					return
				}
				done <- err
			}()
			stopError := "Desktop bridge: execution disabled by local stop"
			expected := vmguest.ErrIndeterminate.Error() + "\n" + stopError
			if cancelBeforeHeaders {
				<-entered
				scope := executionlease.Scope{InstallationID: "installation", OwnerUID: string(id.OwnerUID), ToolCallUID: string(id.ToolCallUID), AttemptID: id.AttemptID, PolicyDigest: id.PolicyDigest}
				_, cause := runtime.ExecutionChallenge(context.Background(), h, scope, time.Now().Add(time.Minute))
				require.EqualError(t, cause, stopError)
				cancel(cause)
				expected = vmguest.ErrIndeterminate.Error() + "\n" + fmt.Sprintf("Post %q: %s", endpoint+"/exec", stopError)
			}
			require.EqualError(t, <-done, expected)
		})
	}
}
