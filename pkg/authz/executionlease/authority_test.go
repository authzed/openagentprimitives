package executionlease

import (
	"context"
	"errors"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
	"time"
)

func durableFixture(t *testing.T) (*KubernetesAuthority, client.Client, RenewalRequest) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	installation := &api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "install", UID: "installation-uid", Generation: 1}, Spec: api.SandboxExecutionAuthoritySpec{InstallationID: "install", Enabled: true, TransportSecretName: "bridge", SigningSecretName: "bridge"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "bridge", UID: "secret-uid"}, Data: map[string][]byte{"credential": []byte("synthetic")}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.SandboxExecutionAuthority{}, &api.SandboxExecutionLease{}).WithObjects(installation, secret).Build()
	a := &KubernetesAuthority{Client: c, Reader: c, Installation: client.ObjectKeyFromObject(installation), Check: func(context.Context, RenewalRequest) error { return nil }}
	r := RenewalRequest{Scope: Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}, Nonce: "nonce", AbsoluteExpiry: time.Now().Add(time.Minute).Truncate(time.Second)}
	return a, c, r
}
func TestDurableAuthorityDisableAndEnableNeverRevivesAttempt(t *testing.T) {
	a, c, r := durableFixture(t)
	ctx := context.Background()
	_, _, err := a.Advance(ctx, r)
	require.NoError(t, err)
	var install api.SandboxExecutionAuthority
	require.NoError(t, c.Get(ctx, a.Installation, &install))
	install.Spec.Enabled = false
	install.Generation++
	require.NoError(t, c.Update(ctx, &install))
	_, _, err = a.Advance(ctx, r)
	require.Error(t, err)
	require.NoError(t, c.Get(ctx, a.Installation, &install))
	install.Spec.Enabled = true
	install.Generation++
	require.NoError(t, c.Update(ctx, &install))
	_, _, err = a.Advance(ctx, r)
	require.Error(t, err)
	r.Scope.AttemptID = "new-attempt"
	_, _, err = a.Advance(ctx, r)
	require.NoError(t, err)
}
func TestDurableAuthorityCredentialRotationFencesAttempt(t *testing.T) {
	a, c, r := durableFixture(t)
	ctx := context.Background()
	_, _, err := a.Advance(ctx, r)
	require.NoError(t, err)
	var secret corev1.Secret
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "bridge"}, &secret))
	secret.Data["credential"] = []byte("rotated")
	require.NoError(t, c.Update(ctx, &secret))
	_, _, err = a.Advance(ctx, r)
	require.Error(t, err)
}
func TestDurableAuthorityRequiresChecker(t *testing.T) {
	a, _, r := durableFixture(t)
	a.Check = nil
	_, _, err := a.Advance(context.Background(), r)
	require.Error(t, err)
}

func TestFreshCheckFailurePermanentlyRevokesAttempt(t *testing.T) {
	a, _, r := durableFixture(t)
	ctx := context.Background()
	_, _, err := a.Advance(ctx, r)
	require.NoError(t, err)
	a.Check = func(context.Context, RenewalRequest) error { return errors.New("tool withdrawn") }
	_, _, err = a.Advance(ctx, r)
	require.Error(t, err)
	a.Check = func(context.Context, RenewalRequest) error { return nil }
	_, _, err = a.Advance(ctx, r)
	require.ErrorContains(t, err, "revoked")
}
func TestUnobservedDisableEnableCycleFencesExistingAttempt(t *testing.T) {
	a, c, r := durableFixture(t)
	ctx := context.Background()
	_, _, err := a.Advance(ctx, r)
	require.NoError(t, err)
	var install api.SandboxExecutionAuthority
	require.NoError(t, c.Get(ctx, a.Installation, &install))
	install.Generation += 2
	require.NoError(t, c.Update(ctx, &install))
	_, _, err = a.Advance(ctx, r)
	require.Error(t, err)
}

func TestInstallationIdentityChangeCannotRebindAttempt(t *testing.T) {
	a, c, r := durableFixture(t)
	ctx := context.Background()
	_, _, err := a.Advance(ctx, r)
	require.NoError(t, err)
	var install api.SandboxExecutionAuthority
	require.NoError(t, c.Get(ctx, a.Installation, &install))
	install.Spec.InstallationID = "replacement"
	install.Generation++
	require.NoError(t, c.Update(ctx, &install))
	r.Scope.InstallationID = "replacement"
	_, _, err = a.Advance(ctx, r)
	require.Error(t, err)
}

func TestSigningRotateBackAndIssuerRestartCannotReviveAttempt(t *testing.T) {
	a, c, r := durableFixture(t)
	ctx := context.Background()
	var install api.SandboxExecutionAuthority
	require.NoError(t, c.Get(ctx, a.Installation, &install))
	install.Spec.SigningSecretName = "signing"
	require.NoError(t, c.Update(ctx, &install))
	signing := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "signing", UID: "signing-uid"}, Data: map[string][]byte{"key": []byte("original")}}
	require.NoError(t, c.Create(ctx, signing))
	_, _, err := a.Advance(ctx, r)
	require.NoError(t, err)
	signing.Data["key"] = []byte("rotated")
	require.NoError(t, c.Update(ctx, signing))
	signing.Data["key"] = []byte("original")
	require.NoError(t, c.Update(ctx, signing))
	// A new issuer has no process-local memory of either rotation, and the
	// host still trusts the original public key. Transport Secret is unchanged.
	restarted := &KubernetesAuthority{Client: c, Reader: c, Installation: a.Installation, Check: a.Check}
	_, _, err = restarted.Advance(ctx, r)
	require.Error(t, err)
	r.Scope.AttemptID = "fresh-after-rotation"
	_, _, err = restarted.Advance(ctx, r)
	require.NoError(t, err)
}
