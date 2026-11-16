package toolcall

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"testing"
	"time"
)

func TestHoldReleasedBetweenRenewalsDoesNotAuthorizeExistingAttempt(t *testing.T) {
	r, tc, _, _ := invocationFixture(t)
	tc.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	h := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "brief-hold", UID: "brief-hold-uid", Namespace: tc.Namespace, CreationTimestamp: metav1.Now()}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Name: "parent", Namespace: tc.Namespace}}, Status: api.SessionHoldStatus{Phase: api.SessionHoldPhaseReleased, ReleaseNonce: "synthetic-nonce", ReleaseWitnessUID: "witness-uid", ReleasedAt: &metav1.Time{Time: time.Now()}}}
	require.NoError(t, r.Client.Create(context.Background(), h))
	if h.Status.ReleaseNonce != "" {
		w := executionlease.ReleaseWitness(h)
		w.UID = "witness-uid"
		w.CreationTimestamp = *h.Status.ReleasedAt
		require.NoError(t, r.Client.Create(context.Background(), w))
	}
	_, err := r.invocationOwner(context.Background(), tc)
	require.Error(t, err)
	tc.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Minute))
	_, err = r.invocationOwner(context.Background(), tc)
	require.NoError(t, err)
}
func TestInvocationMissingExecutionAuthorityFailsClosed(t *testing.T) {
	r, tc, resolved, f := invocationFixture(t)
	r.ExecutionSigner = nil
	guardBinding1, err := r.resolveExecutionBinding(context.Background(), tc, resolved)
	guardBinding1.stop()
	require.Error(t, err)
	require.Zero(t, f.physicalGuestCreates)
}

func configureExecutionAuthority(t *testing.T, r *Reconciler, f *invocationRuntime) {
	t.Helper()
	ctx := context.Background()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: priv}, nil)
	require.NoError(t, err)
	r.ExecutionSigner = signer
	r.APIReader = r.Client
	r.ExecutionAuthority = client.ObjectKey{Namespace: "default", Name: "synthetic-install"}
	install := &api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Name: r.ExecutionAuthority.Name, Namespace: "default", UID: "install-uid", Generation: 1}, Spec: api.SandboxExecutionAuthoritySpec{InstallationID: "synthetic-install", Enabled: true, TransportSecretName: "synthetic-bridge", SigningSecretName: "synthetic-bridge"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "synthetic-bridge", Namespace: "default", UID: "secret-uid"}, Data: map[string][]byte{"credential": []byte("synthetic")}}
	require.NoError(t, r.Client.Create(ctx, install))
	require.NoError(t, r.Client.Create(ctx, secret))
	f.leaseKey = pub
}
func (f *invocationRuntime) ExecutionChallenge(_ context.Context, _ sandboxkinds.Handle, s executionlease.Scope, expiry time.Time) (executionlease.RenewalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leaseVerifier == nil {
		f.leaseVerifier = executionlease.NewVerifier(s, f.leaseKey, expiry, time.Now)
	}
	return f.leaseVerifier.Challenge()
}
func (f *invocationRuntime) AcceptExecutionGrant(ctx context.Context, _ sandboxkinds.Handle, g executionlease.Grant) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leaseVerifier.Accept(ctx, g)
}

func TestCallCreatedWhileHeldCannotAuthorizeAfterRelease(t *testing.T) {
	r, tc, _, _ := invocationFixture(t)
	tc.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	released := metav1.Now()
	h := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "older-hold", Namespace: tc.Namespace, CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour))}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Name: "parent", Namespace: tc.Namespace}}, Status: api.SessionHoldStatus{Phase: api.SessionHoldPhaseReleased, ReleasedAt: &released}}
	require.NoError(t, r.Client.Create(context.Background(), h))
	_, err := r.invocationOwner(context.Background(), tc)
	require.Error(t, err)
}

func TestUnissuedAttemptCannotSurviveInstallationDisableEnable(t *testing.T) {
	r, tc, resolved, _ := invocationFixture(t)
	ctx := context.Background()
	// Fail after durable attempt intent but before issuance by removing the host
	// lease contract; the next reconcile must retain the original authority epoch.
	rt := r.Runtimes["invocation-test"]
	r.Runtimes["invocation-test"] = &invocationNoLeaseRuntime{Runtime: rt, InvocationRuntime: rt.(sandboxkinds.InvocationRuntime), RevocableRuntime: rt.(sandboxkinds.RevocableRuntime), FileTransferer: rt.(sandboxkinds.FileTransferer)}
	guardBinding2, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding2.stop()
	require.Error(t, err)
	require.NotNil(t, tc.Status.Execution)
	var install api.SandboxExecutionAuthority
	require.NoError(t, r.Client.Get(ctx, r.ExecutionAuthority, &install))
	install.Generation += 2
	require.NoError(t, r.Client.Update(ctx, &install))
	r.Runtimes["invocation-test"] = rt
	guardBinding3, err := r.resolveExecutionBinding(ctx, tc, resolved)
	guardBinding3.stop()
	require.Error(t, err)
}

type invocationNoLeaseRuntime struct {
	sandboxkinds.Runtime
	sandboxkinds.InvocationRuntime
	sandboxkinds.RevocableRuntime
	sandboxkinds.FileTransferer
}

func TestOperatorReleaseClockBehindAPICreationCannotAdmitQueuedCall(t *testing.T) {
	r, tc, _, _ := invocationFixture(t)
	tc.CreationTimestamp = metav1.NewTime(time.Now())
	laggingRelease := metav1.NewTime(time.Now().Add(-time.Hour))
	h := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "skewed-release", Namespace: tc.Namespace}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Name: "parent", Namespace: tc.Namespace}}, Status: api.SessionHoldStatus{Phase: api.SessionHoldPhaseReleased, ReleasedAt: &laggingRelease}}
	require.NoError(t, r.Client.Create(context.Background(), h))
	_, err := r.invocationOwner(context.Background(), tc)
	require.Error(t, err)
}
