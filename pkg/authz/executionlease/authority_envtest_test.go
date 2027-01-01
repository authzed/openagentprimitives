//go:build integration

package executionlease

import (
	"context"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"os"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"testing"
	"time"
)

func TestMain(m *testing.M) { os.Exit(testenv.RunPackage(m)) }
func TestAuthorityEnvtestRevocationWinsConcurrentRenewal(t *testing.T) {
	ctx := context.Background()
	env := testenv.Shared(t)
	install := &api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "install"}, Spec: api.SandboxExecutionAuthoritySpec{InstallationID: "install", Enabled: true, TransportSecretName: "bridge", SigningSecretName: "bridge"}}
	require.NoError(t, env.Client.Create(ctx, install))
	require.NoError(t, env.Client.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "bridge"}, Data: map[string][]byte{"credential": []byte("synthetic")}}))
	a := &KubernetesAuthority{Client: env.Client, Reader: env.Client, Installation: client.ObjectKeyFromObject(install), Check: func(context.Context, RenewalRequest) error { return nil }}
	r := RenewalRequest{Scope: Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}, Nonce: "nonce", AbsoluteExpiry: time.Now().Add(time.Minute).Truncate(time.Second)}
	_, _, err := a.Advance(ctx, r)
	require.NoError(t, err)
	a.Check = func(ctx context.Context, _ RenewalRequest) error {
		var lease api.SandboxExecutionLease
		if err := env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: LeaseName(r.Scope)}, &lease); err != nil {
			return err
		}
		lease.Status.Revoked = true
		lease.Status.Reason = "concurrent hold"
		return env.Client.Status().Update(ctx, &lease)
	}
	_, _, err = a.Advance(ctx, r)
	require.Error(t, err)
	a.Check = func(context.Context, RenewalRequest) error { return nil }
	_, _, err = a.Advance(ctx, r)
	require.ErrorContains(t, err, "revoked")
}

func TestAuthorityEnvtestSigningRotateBackSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	env := testenv.Shared(t)
	install := &api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "install"}, Spec: api.SandboxExecutionAuthoritySpec{InstallationID: "install", Enabled: true, TransportSecretName: "bridge", SigningSecretName: "signing"}}
	require.NoError(t, env.Client.Create(ctx, install))
	transport := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "bridge"}, Data: map[string][]byte{"credential": []byte("unchanged")}}
	require.NoError(t, env.Client.Create(ctx, transport))
	signing := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "signing"}, Data: map[string][]byte{"key": []byte("original")}}
	require.NoError(t, env.Client.Create(ctx, signing))
	a := &KubernetesAuthority{Client: env.Client, Reader: env.Client, Installation: client.ObjectKeyFromObject(install), Check: func(context.Context, RenewalRequest) error { return nil }}
	request := RenewalRequest{Scope: Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}, Nonce: "nonce", AbsoluteExpiry: time.Now().Add(time.Minute).Truncate(time.Second)}
	generation, _, err := a.Advance(ctx, request)
	require.NoError(t, err)
	signing.Data["key"] = []byte("temporary")
	require.NoError(t, env.Client.Update(ctx, signing))
	signing.Data["key"] = []byte("original")
	require.NoError(t, env.Client.Update(ctx, signing))
	restarted := &KubernetesAuthority{Client: env.Client, Reader: env.Client, Installation: a.Installation, Check: a.Check}
	_, _, err = restarted.Advance(ctx, request)
	require.Error(t, err)
	request.Scope.AttemptID = "new-attempt"
	newGeneration, _, err := restarted.Advance(ctx, request)
	require.NoError(t, err)
	require.Greater(t, newGeneration, generation)
	var unchanged corev1.Secret
	require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(transport), &unchanged))
	require.Equal(t, transport.ResourceVersion, unchanged.ResourceVersion)
}
