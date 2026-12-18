//go:build integration

// pkg/controllers/agentsession/browsercatalog_hold_envtest_test.go
//
// A RUNNING session whose bound identity, or that identity's backing Secret,
// is deleted and recreated keeps its prior login catalog -- and so its prior
// hosts -- and lists nothing new until the identity verifies again. The same
// conditions at start or wake still fail (missing) or requeue (unverified);
// those are pinned in browsercatalog_envtest_test.go and
// browsercatalog_fingerprint_envtest_test.go. This file also pins the secret
// source's fingerprint: an edit to the login Secret re-lists.
package agentsession_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/directcred"
)

// seedRunnerReady marks the session's runner as having started, which is what
// makes a later identity outage a mid-session one.
func seedRunnerReady(t *testing.T, ctx context.Context, env *testenv.Env, name string) {
	t.Helper()
	var live spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, &live))
	meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
		Type:   string(spiceboxv1alpha1.AgentSessionConditionRunnerReady),
		Status: metav1.ConditionTrue,
		Reason: "RunnerReady",
	})
	require.NoError(t, env.Client.Status().Update(ctx, &live), "seed RunnerReady")
}

func onePasswordIdentity(name, tokenSecret string) *spiceboxv1alpha1.AgentIdentity {
	return &spiceboxv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentIdentitySpec{
			Credentials: []spiceboxv1alpha1.AgentCredential{{
				Name: "logins", Type: "directCredentials",
				DirectCredentials: &spiceboxv1alpha1.DirectCredentialsSource{
					Source:    directcred.SourceOnePassword,
					SecretRef: spiceboxv1alpha1.DirectCredentialSecretRef{Name: tokenSecret, Key: "token"},
					Vault:     "Engineering",
				},
			}},
		},
	}
}

func identityHostsOf(rt spiceboxv1alpha1.ResolvedBrowserToolbox) map[string]bool {
	hosts := map[string]bool{}
	for _, s := range rt.EffectiveSites {
		if s.Source == "identity" {
			hosts[s.Host] = true
		}
	}
	return hosts
}

// TestBrowserCatalogHeldWhileRunningIdentityIsRecreated walks a running
// session through its identity being deleted, recreated unverified, and
// verified again against a new token.
func TestBrowserCatalogHeldWhileRunningIdentityIsRecreated(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	require.NoError(t, env.Client.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "btb-hold-token", Namespace: "default"},
		Data:       map[string][]byte{"token": []byte("tok-h1")},
	}), "create token Secret")
	require.NoError(t, env.Client.Create(ctx, onePasswordIdentity("btb-hold-id", "btb-hold-token")), "create AgentIdentity")
	markIdentityVerified(t, env, "btb-hold-id", spiceboxv1alpha1.PinnedVault{
		Credential: "logins", VaultID: "vault-123", VaultName: "Engineering",
		TokenFingerprint: agentsession.SecretTokenHash([]byte("tok-h1")),
	})
	require.NoError(t, env.Client.Create(ctx, browserToolboxBoundTo("btb-hold", "btb-hold-id")), "create BrowserToolbox")
	ac := classWithBrowsers("ac-browser-hold", spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: "btb-hold"})
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	require.NoError(t, env.Client.Create(ctx, validSession("s-browser-hold", "ac-browser-hold")), "create AgentSession")
	key := types.NamespacedName{Namespace: "default", Name: "s-browser-hold"}
	reconcileToWork(t, ctx, r, "s-browser-hold")
	seedRunnerReady(t, ctx, env, "s-browser-hold")
	reconcileToWork(t, ctx, r, "s-browser-hold")

	started := firstBrowser(t, ctx, env, "s-browser-hold")
	require.Len(t, started.Catalog, 1)
	require.Equal(t, "login-tok-h1", started.Catalog[0].ID, "precondition: catalog listed against tok-h1")
	require.True(t, identityHostsOf(started)["vaultapp.example.com"], "precondition: the login's host is allowed")
	listsAtStart, _ := fakeBrowserOP.snapshot()

	assertHeld := func(stage string) {
		t.Helper()
		for i := 0; i < 3; i++ {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			assert.NoError(t, err, "%s: a held catalog does not requeue the reconcile", stage)
		}
		var got spiceboxv1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, key, &got))
		assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "%s: the running session stays alive", stage)
		held := firstBrowser(t, ctx, env, "s-browser-hold")
		assert.Equal(t, started.Catalog, held.Catalog, "%s: the prior catalog is kept", stage)
		assert.Equal(t, started.CatalogFingerprint, held.CatalogFingerprint, "%s: the prior fingerprint is kept", stage)
		assert.Equal(t, identityHostsOf(started), identityHostsOf(held), "%s: no host is granted or dropped", stage)
		lists, _ := fakeBrowserOP.snapshot()
		assert.Equal(t, listsAtStart, lists, "%s: nothing is listed until the identity verifies again", stage)
	}

	// Deleted.
	require.NoError(t, env.Client.Delete(ctx, onePasswordIdentity("btb-hold-id", "btb-hold-token")), "delete AgentIdentity")
	assertHeld("identity deleted")

	// Recreated, against a rotated token, not yet verified.
	var tok corev1.Secret
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "btb-hold-token"}, &tok))
	tok.Data["token"] = []byte("tok-h2")
	require.NoError(t, env.Client.Update(ctx, &tok), "rotate the token")
	require.NoError(t, env.Client.Create(ctx, onePasswordIdentity("btb-hold-id", "btb-hold-token")), "recreate AgentIdentity")
	assertHeld("identity recreated, unverified")

	// Verified again: the catalog re-lists against the new token.
	markIdentityVerified(t, env, "btb-hold-id", spiceboxv1alpha1.PinnedVault{
		Credential: "logins", VaultID: "vault-123", VaultName: "Engineering",
		TokenFingerprint: agentsession.SecretTokenHash([]byte("tok-h2")),
	})
	reconcileToWork(t, ctx, r, "s-browser-hold")
	relisted := firstBrowser(t, ctx, env, "s-browser-hold")
	require.Len(t, relisted.Catalog, 1)
	assert.Equal(t, "login-tok-h2", relisted.Catalog[0].ID, "re-verified: the catalog is listed against the new token")
	lists, _ := fakeBrowserOP.snapshot()
	assert.Equal(t, listsAtStart+1, lists, "exactly one re-list once verified")
}

// TestBrowserCatalogHeldWhileRunningSecretIsDeleted: the secret source's login
// Secret going away mid-session keeps the prior catalog rather than failing
// the session.
func TestBrowserCatalogHeldWhileRunningSecretIsDeleted(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	require.NoError(t, env.Client.Create(ctx, browserLoginSecret("btb-hsec-logins", "held.example.com", browserPassSentinel)), "create login Secret")
	require.NoError(t, env.Client.Create(ctx, browserLoginIdentity("btb-hsec-id", "btb-hsec-logins")), "create AgentIdentity")
	markIdentityVerified(t, env, "btb-hsec-id")
	require.NoError(t, env.Client.Create(ctx, browserToolboxBoundTo("btb-hsec", "btb-hsec-id")), "create BrowserToolbox")
	ac := classWithBrowsers("ac-browser-hsec", spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: "btb-hsec"})
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	require.NoError(t, env.Client.Create(ctx, validSession("s-browser-hsec", "ac-browser-hsec")), "create AgentSession")
	key := types.NamespacedName{Namespace: "default", Name: "s-browser-hsec"}
	reconcileToWork(t, ctx, r, "s-browser-hsec")
	seedRunnerReady(t, ctx, env, "s-browser-hsec")
	reconcileToWork(t, ctx, r, "s-browser-hsec")
	before := firstBrowser(t, ctx, env, "s-browser-hsec")
	require.Len(t, before.Catalog, 1)

	require.NoError(t, env.Client.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "btb-hsec-logins", Namespace: "default"}}))
	for i := 0; i < 3; i++ {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		assert.NoError(t, err, "a held catalog does not requeue the reconcile")
	}
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, key, &got))
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "the running session stays alive")
	after := firstBrowser(t, ctx, env, "s-browser-hsec")
	assert.Equal(t, before.Catalog, after.Catalog, "the prior catalog is kept")
	assert.True(t, identityHostsOf(after)["held.example.com"], "the prior host stays allowed")
}

// TestBrowserCatalogRelistsOnLoginSecretEdit: the secret source's catalog IS
// its Secret, so the fingerprint follows the Secret's resourceVersion and an
// added login lands without a wake.
func TestBrowserCatalogRelistsOnLoginSecretEdit(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	require.NoError(t, env.Client.Create(ctx, browserLoginSecret("btb-edit-logins", "first.example.com", browserPassSentinel)), "create login Secret")
	require.NoError(t, env.Client.Create(ctx, browserLoginIdentity("btb-edit-id", "btb-edit-logins")), "create AgentIdentity")
	markIdentityVerified(t, env, "btb-edit-id")
	require.NoError(t, env.Client.Create(ctx, browserToolboxBoundTo("btb-edit", "btb-edit-id")), "create BrowserToolbox")
	ac := classWithBrowsers("ac-browser-edit", spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: "btb-edit"})
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	require.NoError(t, env.Client.Create(ctx, validSession("s-browser-edit", "ac-browser-edit")), "create AgentSession")
	reconcileToWork(t, ctx, r, "s-browser-edit")
	before := firstBrowser(t, ctx, env, "s-browser-edit")
	require.Len(t, before.Catalog, 1)
	require.Equal(t, "first.example.com", before.Catalog[0].ID)

	var sec corev1.Secret
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "btb-edit-logins"}, &sec))
	sec.Data["second.example.com.username"] = []byte("carol@example.com")
	sec.Data["second.example.com.password"] = []byte(browserPassSentinel)
	require.NoError(t, env.Client.Update(ctx, &sec), "add a login to the Secret")

	reconcileToWork(t, ctx, r, "s-browser-edit")
	after := firstBrowser(t, ctx, env, "s-browser-edit")
	ids := make([]string, 0, len(after.Catalog))
	for _, l := range after.Catalog {
		ids = append(ids, l.ID)
	}
	assert.Equal(t, []string{"first.example.com", "second.example.com"}, ids, "the edited Secret re-lists without a wake")
	assert.NotEqual(t, before.CatalogFingerprint, after.CatalogFingerprint, "the fingerprint follows the Secret")
	assert.True(t, identityHostsOf(after)["second.example.com"], "the added login's host is allowed")
}
