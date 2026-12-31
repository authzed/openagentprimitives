//go:build integration

// pkg/controllers/agentsession/runner_identity_rbac_e2e_test.go
package agentsession_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentstatus"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// TestRunnerSAReadsPinnedAgentIdentityViaRBAC is the end-to-end authorization
// check for the toolBundle credential-resolution fix. The unit test
// (TestReconcileToolBundlePinsAgentIdentity) asserts the per-session Role
// *contains* the agentidentities rule; this test goes one step further and
// asserts the envtest apiserver actually GRANTS the runner ServiceAccount `get`
// on the pinned AgentIdentity through the real Role→RoleBinding→SA chain — the
// exact authorization the runner pod relies on when it reads the identity to
// resolve a sandbox-tool credential (e.g. GITHUB_TOKEN for gh). This is the
// real-world failure the user hit: "agentidentities ... is forbidden: User
// system:serviceaccount:...-runner-sa cannot get resource agentidentities".
//
// The in-process E2E harness can't cover this: its runner uses the manager's
// (admin) client, so it never exercises the per-session SA's RBAC. Impersonating
// the SA against the real apiserver is the faithful end-to-end check.
//
// Self-validating: the negative control (a different, non-pinned AgentIdentity
// must be FORBIDDEN) proves the apiserver enforces RBAC. Without enforcement the
// negative case would also succeed and fail this assertion — so a green test
// means the positive case is meaningful, not vacuous.
func TestRunnerSAReadsPinnedAgentIdentityViaRBAC(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newReconciler(t, env)

	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.SpiceboxClass{
		ObjectMeta: metav1.ObjectMeta{Name: "gh-rbac-class"},
		Spec: spiceboxv1alpha1.SpiceboxClassSpec{
			Image:     "spicebox-sandbox:dev",
			Resources: spiceboxv1alpha1.SpiceboxResources{CPU: resource.MustParse("100m"), Memory: resource.MustParse("64Mi"), EphemeralStorage: resource.MustParse("16Mi")},
			Tools:     []spiceboxv1alpha1.SpiceboxTool{{Name: "gh", Command: []string{"/usr/bin/gh"}}},
		},
	}), "create SpiceboxClass")

	// The identity the runner SA must be able to read...
	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "pinned-id", Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentIdentitySpec{
			Credentials: []spiceboxv1alpha1.AgentCredential{{
				Name: "github-token", Type: "static",
				Static: &spiceboxv1alpha1.StaticCredentialSource{
					SecretRef: spiceboxv1alpha1.SecretKeyRef{Name: "gh-token-secret", Key: "token"},
				},
			}},
		},
	}), "create pinned AgentIdentity")
	// ...and a second the runner SA must NOT be able to read (negative control).
	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "other-id", Namespace: "default"},
	}), "create non-pinned AgentIdentity")

	ac := validClass("ac-gh-rbac")
	ac.Spec.AgentIdentity = "pinned-id"
	ac.Spec.ToolBundles = []spiceboxv1alpha1.ToolBundle{
		{Name: "github", Class: "gh-rbac-class", Toolspecs: []string{}},
	}
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	sess := validSession("ghrbac", "ac-gh-rbac")
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
	for i := 0; i < 5; i++ {
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
	}
	// The runner SA/Role/RoleBinding are built once the bundle is Ready.
	var bs spiceboxv1alpha1.SpiceboxSession
	require.NoError(t,
		env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "ghrbac-github"}, &bs),
		"bundle SpiceboxSession should be created")
	bs.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonPodReady, LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, env.Client.Status().Update(ctx, &bs), "stamp bundle Ready=True")
	for i := 0; i < 3; i++ {
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
	}

	// Sanity: the SA exists (one leg of the chain the apiserver evaluates).
	require.NoError(t,
		env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "ghrbac-runner-sa"}, &corev1.ServiceAccount{}),
		"runner ServiceAccount should exist")

	// Build a client that impersonates the runner ServiceAccount — exactly how
	// the runner pod's in-cluster credentials authenticate to the apiserver.
	saCfg := rest.CopyConfig(env.Cfg)
	saCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:default:ghrbac-runner-sa",
	}
	saClient, err := client.New(saCfg, client.Options{Scheme: env.Scheme})
	require.NoError(t, err, "build runner-SA-impersonating client")

	// Positive: the runner SA CAN read its pinned AgentIdentity (the fix).
	var got spiceboxv1alpha1.AgentIdentity
	require.NoError(t,
		saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "pinned-id"}, &got),
		"runner SA must be allowed to get its pinned AgentIdentity — this is what the fix grants")

	// Negative control: the runner SA is FORBIDDEN to read a different identity.
	// Confirms the rule is pinned by name AND that the apiserver enforces RBAC
	// (so the positive assertion above is meaningful, not vacuous).
	err = saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "other-id"}, &spiceboxv1alpha1.AgentIdentity{})
	assert.True(t, apierrors.IsForbidden(err),
		"runner SA must be FORBIDDEN to get a non-pinned AgentIdentity; got: %v", err)

	// The exiting runner stamps the wake-requested-at annotation on its own
	// session when a message lands as it idles. That is a metadata patch, not
	// the status subresource the runner already owns — the in-process E2E
	// harness runs the runner on the manager's admin client and would never
	// notice the missing grant, so assert the real Role→RoleBinding→SA chain
	// authorizes it against an enforcing apiserver.
	t.Run("runner SA can stamp its own wake annotation, and only its own", func(t *testing.T) {
		var own spiceboxv1alpha1.AgentSession
		require.NoError(t, saClient.Get(ctx, client.ObjectKeyFromObject(sess), &own), "runner SA gets its own session")
		base := own.DeepCopy()
		if own.Annotations == nil {
			own.Annotations = map[string]string{}
		}
		own.Annotations[spiceboxv1alpha1.AnnotationWakeRequestedAt] = time.Now().UTC().Format(time.RFC3339Nano)
		require.NoError(t, saClient.Patch(ctx, &own, client.MergeFrom(base)),
			"runner SA must be allowed to patch its OWN AgentSession — without it a post-idle wake 403s and the message strands")

		// Negative control: a different session in the same namespace is off
		// limits, proving the grant is pinned and the apiserver enforces it.
		other := validSession("ghrbac-other", "ac-gh-rbac")
		require.NoError(t, env.Client.Create(ctx, other), "create second AgentSession")
		otherBase := other.DeepCopy()
		other.Annotations = map[string]string{spiceboxv1alpha1.AnnotationWakeRequestedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		perr := saClient.Patch(ctx, other, client.MergeFrom(otherBase))
		assert.True(t, apierrors.IsForbidden(perr),
			"runner SA must be FORBIDDEN to patch another session; got: %v", perr)
	})
}

// TestRunnerSAReadsBundleAgentIdentityViaRBAC covers a ToolBundle that names
// its own AgentIdentity. The runner resolves that bundle's credential
// descriptors from the bundle's identity, not the class's, so the per-session
// Role has to grant `get` on it too — pinning only the class-level name left
// such a session failing at start with "agentidentities ... is forbidden".
//
// The read under test is the production one: runner.BundleRuntimeIdentity,
// called through a client impersonating the session's runner ServiceAccount.
// The class deliberately names NO identity of its own, which is the shape with
// no other grant to hide behind.
func TestRunnerSAReadsBundleAgentIdentityViaRBAC(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newReconciler(t, env)

	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.SpiceboxClass{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle-id-rbac-class"},
		Spec: spiceboxv1alpha1.SpiceboxClassSpec{
			Image:     "spicebox-sandbox:dev",
			Resources: spiceboxv1alpha1.SpiceboxResources{CPU: resource.MustParse("100m"), Memory: resource.MustParse("64Mi"), EphemeralStorage: resource.MustParse("16Mi")},
			Tools:     []spiceboxv1alpha1.SpiceboxTool{{Name: "gh", Command: []string{"/usr/bin/gh"}}},
		},
	}), "create SpiceboxClass")

	identity := func(name, secret string) *spiceboxv1alpha1.AgentIdentity {
		return &spiceboxv1alpha1.AgentIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: spiceboxv1alpha1.AgentIdentitySpec{
				Credentials: []spiceboxv1alpha1.AgentCredential{{
					Name: "github-token", Type: "static",
					Static: &spiceboxv1alpha1.StaticCredentialSource{
						SecretRef: spiceboxv1alpha1.SecretKeyRef{Name: secret, Key: "token"},
					},
				}},
			},
		}
	}
	require.NoError(t, env.Client.Create(ctx, identity("bundle-own-id", "bundle-own-secret")), "create the bundle's AgentIdentity")
	require.NoError(t, env.Client.Create(ctx, identity("bundle-next-id", "bundle-next-secret")), "create the AgentIdentity the bundle moves to")
	require.NoError(t, env.Client.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle-own-secret", Namespace: "default"},
		StringData: map[string]string{"token": "not-a-real-token"},
	}), "create the bundle identity's credential Secret")

	ac := validClass("ac-bundle-id-rbac")
	ac.Spec.ToolBundles = []spiceboxv1alpha1.ToolBundle{
		{Name: "github", Class: "bundle-id-rbac-class", Toolspecs: []string{}, AgentIdentity: "bundle-own-id"},
	}
	require.Empty(t, ac.Spec.AgentIdentity, "the class must name no identity of its own for this case")
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	sess := validSession("bundleidrbac", "ac-bundle-id-rbac")
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
	reconcile := func(n int) {
		for i := 0; i < n; i++ {
			_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
		}
	}
	reconcile(5)
	var bs spiceboxv1alpha1.SpiceboxSession
	require.NoError(t,
		env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "bundleidrbac-github"}, &bs),
		"bundle SpiceboxSession should be created")
	bs.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonPodReady, LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, env.Client.Status().Update(ctx, &bs), "stamp bundle Ready=True")
	reconcile(3)
	require.NoError(t,
		env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "bundleidrbac-runner-sa"}, &corev1.ServiceAccount{}),
		"runner ServiceAccount should exist")

	saCfg := rest.CopyConfig(env.Cfg)
	saCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:default:bundleidrbac-runner-sa",
	}
	saClient, err := client.New(saCfg, client.Options{Scheme: env.Scheme})
	require.NoError(t, err, "build runner-SA-impersonating client")

	// readAsRunner performs the runner's own per-bundle identity read against
	// the class as it currently stands.
	readAsRunner := func(t *testing.T) (runner.RuntimeIdentity, error) {
		t.Helper()
		var class spiceboxv1alpha1.AgentClass
		require.NoError(t, saClient.Get(ctx, client.ObjectKeyFromObject(ac), &class), "runner SA gets its AgentClass")
		require.Len(t, class.Spec.ToolBundles, 1)
		return runner.BundleRuntimeIdentity(ctx, saClient, "default", runner.RuntimeIdentity{},
			sess, &class, class.Spec.ToolBundles[0], spiceboxv1alpha1.IdentityModeAgent)
	}

	id, err := readAsRunner(t)
	require.NoError(t, err, "the runner must be allowed to read the AgentIdentity its bundle names")
	require.Len(t, id.Credentials, 1, "the bundle identity's credentials must reach the runner")
	assert.Equal(t, "github-token", id.Credentials[0].Name)

	// The grant is the identity object only. Its credential VALUE is resolved
	// by the operator when the ToolCall is dispatched, never by the runner, so
	// the Secret stays out of the runner's reach.
	err = saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "bundle-own-secret"}, &corev1.Secret{})
	assert.True(t, apierrors.IsForbidden(err),
		"runner SA must be FORBIDDEN to get a bundle identity's credential Secret; got: %v", err)

	// Negative control: an identity no bundle names stays unreadable.
	err = saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "bundle-next-id"}, &spiceboxv1alpha1.AgentIdentity{})
	assert.True(t, apierrors.IsForbidden(err),
		"runner SA must be FORBIDDEN to get an AgentIdentity no bundle names; got: %v", err)

	t.Run("the bundle moves to another identity: the grant follows it, and the old one is withdrawn", func(t *testing.T) {
		var live spiceboxv1alpha1.AgentClass
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(ac), &live), "get AgentClass")
		live.Spec.ToolBundles[0].AgentIdentity = "bundle-next-id"
		require.NoError(t, env.Client.Update(ctx, &live), "repoint the bundle's identity")
		markValid(t, env, &live)
		reconcile(3)

		_, err := readAsRunner(t)
		require.NoError(t, err, "the runner must be allowed to read the identity the bundle now names")
		err = saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "bundle-own-id"}, &spiceboxv1alpha1.AgentIdentity{})
		assert.True(t, apierrors.IsForbidden(err),
			"the identity the bundle no longer names must be FORBIDDEN again; got: %v", err)
	})
}

// TestRunnerSAReadsSessionAgentIdentityViaRBAC covers a session that names its
// own AgentIdentity, overriding the class's. The rule is bundle, else session,
// else class, and every party has to agree on it: the operator stamps the
// session's identity onto the bundle's SpiceboxSession, the runner reads the
// session's identity (both the session-level read and the per-bundle read),
// and the per-session Role grants exactly that identity and its Secrets —
// not the class's, which the session no longer uses.
//
// Both reads run through a client impersonating the session's runner
// ServiceAccount against an enforcing apiserver, through the same helpers the
// production runner calls.
func TestRunnerSAReadsSessionAgentIdentityViaRBAC(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newReconciler(t, env)

	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.SpiceboxClass{
		ObjectMeta: metav1.ObjectMeta{Name: "session-id-rbac-class"},
		Spec: spiceboxv1alpha1.SpiceboxClassSpec{
			Image:     "spicebox-sandbox:dev",
			Resources: spiceboxv1alpha1.SpiceboxResources{CPU: resource.MustParse("100m"), Memory: resource.MustParse("64Mi"), EphemeralStorage: resource.MustParse("16Mi")},
			Tools:     []spiceboxv1alpha1.SpiceboxTool{{Name: "gh", Command: []string{"/usr/bin/gh"}}},
		},
	}), "create SpiceboxClass")

	identity := func(name, secret string) *spiceboxv1alpha1.AgentIdentity {
		return &spiceboxv1alpha1.AgentIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: spiceboxv1alpha1.AgentIdentitySpec{
				Credentials: []spiceboxv1alpha1.AgentCredential{{
					Name: "github-token", Type: "static",
					Static: &spiceboxv1alpha1.StaticCredentialSource{
						SecretRef: spiceboxv1alpha1.SecretKeyRef{Name: secret, Key: "token"},
					},
				}},
			},
		}
	}
	secret := func(name string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			StringData: map[string]string{"token": "not-a-real-token"},
		}
	}
	require.NoError(t, env.Client.Create(ctx, identity("sess-tier-class-id", "sess-tier-class-secret")), "create the class's AgentIdentity")
	require.NoError(t, env.Client.Create(ctx, identity("sess-tier-session-id", "sess-tier-session-secret")), "create the session's AgentIdentity")
	require.NoError(t, env.Client.Create(ctx, secret("sess-tier-class-secret")), "create the class identity's Secret")
	require.NoError(t, env.Client.Create(ctx, secret("sess-tier-session-secret")), "create the session identity's Secret")

	ac := validClass("ac-session-id-rbac")
	ac.Spec.AgentIdentity = "sess-tier-class-id"
	// The bundle names no identity of its own, so it inherits: the session's
	// when the session names one, the class's otherwise.
	ac.Spec.ToolBundles = []spiceboxv1alpha1.ToolBundle{
		{Name: "github", Class: "session-id-rbac-class", Toolspecs: []string{}},
	}
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	sess := validSession("sessidrbac", "ac-session-id-rbac")
	sess.Spec.AgentIdentity = "sess-tier-session-id"
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
	reconcile := func(n int) {
		for i := 0; i < n; i++ {
			_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
		}
	}
	reconcile(5)

	// The operator stamps the session's identity onto the bundle session.
	var bs spiceboxv1alpha1.SpiceboxSession
	require.NoError(t,
		env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "sessidrbac-github"}, &bs),
		"bundle SpiceboxSession should be created")
	assert.Equal(t, "sess-tier-session-id", bs.Spec.Agent,
		"the bundle inherits the session's identity, not the class's")
	bs.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonPodReady, LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, env.Client.Status().Update(ctx, &bs), "stamp bundle Ready=True")
	reconcile(3)
	require.NoError(t,
		env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "sessidrbac-runner-sa"}, &corev1.ServiceAccount{}),
		"runner ServiceAccount should exist")

	saCfg := rest.CopyConfig(env.Cfg)
	saCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:default:sessidrbac-runner-sa",
	}
	saClient, err := client.New(saCfg, client.Options{Scheme: env.Scheme})
	require.NoError(t, err, "build runner-SA-impersonating client")

	var class spiceboxv1alpha1.AgentClass
	require.NoError(t, saClient.Get(ctx, client.ObjectKeyFromObject(ac), &class), "runner SA gets its AgentClass")
	var liveSess spiceboxv1alpha1.AgentSession
	require.NoError(t, saClient.Get(ctx, client.ObjectKeyFromObject(sess), &liveSess), "runner SA gets its AgentSession")

	// The session-level read the runner makes at start.
	runnerIdentity := class.Spec.RunnerAgentIdentity(&liveSess, spiceboxv1alpha1.IdentityModeAgent)
	require.Equal(t, "sess-tier-session-id", runnerIdentity, "the runner reads the session's identity")
	require.NoError(t,
		saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: runnerIdentity}, &spiceboxv1alpha1.AgentIdentity{}),
		"the runner must be allowed to read the identity its session names")

	// The per-bundle read.
	id, err := runner.BundleRuntimeIdentity(ctx, saClient, "default", runner.RuntimeIdentity{},
		&liveSess, &class, class.Spec.ToolBundles[0], spiceboxv1alpha1.IdentityModeAgent)
	require.NoError(t, err, "the runner must be allowed to read the identity its bundle inherits from the session")
	require.Len(t, id.Credentials, 1)
	assert.Equal(t, "github-token", id.Credentials[0].Name)

	// The session identity's Secret is readable; the class's identity and its
	// Secret, which this session does not use, are not.
	assert.NoError(t,
		saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "sess-tier-session-secret"}, &corev1.Secret{}),
		"the runner must be allowed to read the session identity's credential Secret")
	err = saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "sess-tier-class-id"}, &spiceboxv1alpha1.AgentIdentity{})
	assert.True(t, apierrors.IsForbidden(err),
		"runner SA must be FORBIDDEN to get the class identity its session overrides; got: %v", err)
	err = saClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "sess-tier-class-secret"}, &corev1.Secret{})
	assert.True(t, apierrors.IsForbidden(err),
		"runner SA must be FORBIDDEN to get the overridden class identity's Secret; got: %v", err)
}

// TestMissingSessionAgentIdentitySurfacesAndHeals covers a session whose own
// spec.agentIdentity names an AgentIdentity that does not exist. The operator
// cannot build a Role that grants the runner its identity, so it must not
// start the runner, and must not sit silently either: it reports the gap on
// AgentIdentityResolved (naming the identity and the session's spec as its
// source) and as a Warning Event, keeps requeueing, and builds the Role once
// the identity is created. It writes nothing on RunnerReady, whose presence
// means a runner was started.
func TestMissingSessionAgentIdentitySurfacesAndHeals(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newReconciler(t, env)
	recorder := record.NewFakeRecorder(16)
	r.Recorder = recorder

	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.SpiceboxClass{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-id-class"},
		Spec: spiceboxv1alpha1.SpiceboxClassSpec{
			Image:     "spicebox-sandbox:dev",
			Resources: spiceboxv1alpha1.SpiceboxResources{CPU: resource.MustParse("100m"), Memory: resource.MustParse("64Mi"), EphemeralStorage: resource.MustParse("16Mi")},
			Tools:     []spiceboxv1alpha1.SpiceboxTool{{Name: "gh", Command: []string{"/usr/bin/gh"}}},
		},
	}), "create SpiceboxClass")

	ac := validClass("ac-missing-session-id")
	ac.Spec.ToolBundles = []spiceboxv1alpha1.ToolBundle{
		{Name: "github", Class: "missing-id-class", Toolspecs: []string{}},
	}
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	sess := validSession("missingsessid", "ac-missing-session-id")
	sess.Spec.AgentIdentity = "not-created-yet-id"
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
	key := client.ObjectKeyFromObject(sess)
	reconcile := func(n int) (last ctrl.Result) {
		for i := 0; i < n; i++ {
			last, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		}
		return last
	}
	reconcile(5)
	var bs spiceboxv1alpha1.SpiceboxSession
	require.NoError(t, env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "missingsessid-github"}, &bs),
		"bundle SpiceboxSession should be created")
	bs.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonPodReady, LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, env.Client.Status().Update(ctx, &bs), "stamp bundle Ready=True")

	res := reconcile(3)
	assert.Positive(t, res.RequeueAfter, "a missing identity requeues so the session heals once it exists")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, key, &got))
	cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAgentIdentityResolved)
	require.NotNil(t, cond, "AgentIdentityResolved must report why the runner has not started")
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentIdentityMissing, cond.Reason)
	assert.Contains(t, cond.Message, "not-created-yet-id", "the condition names the identity")
	assert.Contains(t, cond.Message, "the session's spec.agentIdentity", "the condition names which spec named it")

	var events []string
	for len(recorder.Events) > 0 {
		events = append(events, <-recorder.Events)
	}
	require.Len(t, events, 1, "one Warning Event per change, not one per requeue: %v", events)
	assert.Contains(t, events[0], "Warning AgentIdentityMissing")
	assert.Contains(t, events[0], "not-created-yet-id")

	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionRunnerReady),
		"no RunnerReady while waiting: its presence means a runner was started")
	err := env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "missingsessid-runner"}, &rbacv1.Role{})
	assert.True(t, apierrors.IsNotFound(err), "no Role is built while the identity is missing; got: %v", err)

	// The identity appears: the next reconcile builds the Role, pinned to it.
	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "not-created-yet-id", Namespace: "default"},
	}), "create the session's AgentIdentity")
	reconcile(3)
	var role rbacv1.Role
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "missingsessid-runner"}, &role),
		"the Role is built once the identity exists")
	idRule := findRuleForResource(role.Rules, "agentprimitives.authzed.com", "agentidentities")
	require.NotNil(t, idRule)
	assert.Equal(t, []string{"not-created-yet-id"}, idRule.ResourceNames)
	require.NoError(t, env.Client.Get(ctx, key, &got))
	cond = meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAgentIdentityResolved)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "the missing-identity report clears once it exists")
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentIdentityResolved, cond.Reason)
}

// waitOnMissingSessionIdentity creates a ToolBundle class (plus extra refs)
// and a session whose own spec.agentIdentity does not exist yet, and drives
// it into the missing-identity wait. Returns the reconcile helper.
func waitOnMissingSessionIdentity(t *testing.T, env *testenv.Env, r *agentsession.Reconciler, name string, mutate func(*spiceboxv1alpha1.AgentClass)) func(int) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.SpiceboxClass{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-sbx"},
		Spec: spiceboxv1alpha1.SpiceboxClassSpec{
			Image:     "spicebox-sandbox:dev",
			Resources: spiceboxv1alpha1.SpiceboxResources{CPU: resource.MustParse("100m"), Memory: resource.MustParse("64Mi"), EphemeralStorage: resource.MustParse("16Mi")},
			Tools:     []spiceboxv1alpha1.SpiceboxTool{{Name: "gh", Command: []string{"/usr/bin/gh"}}},
		},
	}), "create SpiceboxClass")
	ac := validClass(name + "-class")
	ac.Spec.ToolBundles = []spiceboxv1alpha1.ToolBundle{{Name: "github", Class: name + "-sbx", Toolspecs: []string{}}}
	if mutate != nil {
		mutate(ac)
	}
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)

	sess := validSession(name, ac.Name)
	sess.Spec.AgentIdentity = name + "-id"
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
	key := client.ObjectKeyFromObject(sess)
	reconcile := func(n int) {
		for i := 0; i < n; i++ {
			_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		}
	}
	reconcile(5)
	var bs spiceboxv1alpha1.SpiceboxSession
	require.NoError(t, env.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: name + "-github"}, &bs),
		"bundle SpiceboxSession should be created")
	bs.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonPodReady, LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, env.Client.Status().Update(ctx, &bs), "stamp bundle Ready=True")
	reconcile(3)

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, key, &got))
	cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAgentIdentityResolved)
	require.NotNil(t, cond, "precondition: the session is waiting on its identity")
	require.Equal(t, spiceboxv1alpha1.ReasonAgentIdentityMissing, cond.Reason)
	return reconcile
}

// assertIdentityWaitEnded asserts that a session whose missing identity has
// since appeared no longer reports the wait, and that the startup surfaces
// (agentstatus.FirstNotReadyGate, read by channelsd's caption and webd's
// couldn't-start notice) name the gate really holding it.
func assertIdentityWaitEnded(t *testing.T, got *spiceboxv1alpha1.AgentSession, wantReason string) {
	t.Helper()
	cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAgentIdentityResolved)
	require.NotNil(t, cond, "the session waited, so it carries AgentIdentityResolved")
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "the wait ends once the identity exists, even when a later gate refuses: %s", cond.Message)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentIdentityResolved, cond.Reason)
	reason, _, ok := agentstatus.FirstNotReadyGate(got)
	assert.True(t, ok, "a refused session reports a not-ready gate")
	assert.Equal(t, wantReason, reason, "the startup surfaces name the refusal, not the identity that now exists")
}

// TestMissingSessionAgentIdentityWaitKeepsStartGates covers what the wait must
// NOT do: count as a started runner. A session waiting on its identity has no
// runner, so a start gate that tightens during the wait — settings that make
// its model fatal, an image pin that drifts under "block" — must still hold it
// once the identity appears, exactly as for any session not yet started.
// Each case runs in its own control plane, because the cluster-wide settings
// it creates would otherwise leak into every other test.
func TestMissingSessionAgentIdentityWaitKeepsStartGates(t *testing.T) {
	t.Run("settings made fatal during the wait: refused once the identity appears, no runner", func(t *testing.T) {
		env := testenv.Start(t)
		ctx := context.Background()
		r := newReconciler(t, env)
		reconcile := waitOnMissingSessionIdentity(t, env, r, "gatesettings", nil)

		require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.ClusterAgentSettings{
			ObjectMeta: metav1.ObjectMeta{Name: spiceboxv1alpha1.ClusterAgentSettingsName},
			// deniedModels is enforced on the catalog path, so a catalog is set.
			Spec: spiceboxv1alpha1.SettingsSpec{
				ModelCatalog: &[]spiceboxv1alpha1.ModelCatalogEntry{{
					Name: "claude-opus-4-8", Provider: "anthropic", Default: true,
					TokenRef: &spiceboxv1alpha1.NamespacedSecretKeyRef{Namespace: "agentprimitives-system", Name: "k", Key: "token"},
				}},
				Limits: &spiceboxv1alpha1.SettingsLimits{DeniedModels: []string{"claude-opus-4-7"}},
			},
		}), "deny the class's model")
		require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.AgentIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: "gatesettings-id", Namespace: "default"},
		}), "the identity appears")
		reconcile(3)

		var got spiceboxv1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "gatesettings"}, &got))
		sa := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSettingsAccepted)
		require.NotNil(t, sa)
		assert.Equal(t, metav1.ConditionFalse, sa.Status)
		assert.Equal(t, "ModelForbidden", sa.Reason)
		assertIdentityWaitEnded(t, &got, "ModelForbidden")
		// The gate returns before the RBAC step: had the wait counted as a
		// started runner, the gate would be skipped and the runner's Role
		// built the moment the identity appeared.
		err := env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "gatesettings-runner"}, &rbacv1.Role{})
		assert.True(t, apierrors.IsNotFound(err), "the start path must stop at the settings gate, before the runner's Role; got: %v", err)
		err = env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "gatesettings-runner"}, &corev1.Pod{})
		assert.True(t, apierrors.IsNotFound(err), "no runner pod for a session the settings refuse; got: %v", err)
	})

	t.Run("image pin drifts under block during the wait: refused once the identity appears, no runner", func(t *testing.T) {
		env := testenv.Start(t)
		ctx := context.Background()
		r := newReconciler(t, env)
		tb := sidecarToolboxWithImage(t, "gatepin-box", "ghcr.io/x/gatepin-box:v1")
		require.NoError(t, env.Client.Create(ctx, tb))
		reconcile := waitOnMissingSessionIdentity(t, env, r, "gatepin", func(ac *spiceboxv1alpha1.AgentClass) {
			ac.Spec.SidecarToolboxes = []spiceboxv1alpha1.AgentClassSidecarToolboxRef{{Name: "gatepin-box", Ref: "gatepin-box"}}
		})

		clusterImageBlockSettings(t, ctx, env)
		stampSidecarToolboxPin(t, ctx, env, tb, "sha256:original",
			string(metav1.ConditionFalse), spiceboxv1alpha1.ReasonPinDrifted)
		require.NoError(t, env.Client.Create(ctx, &spiceboxv1alpha1.AgentIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: "gatepin-id", Namespace: "default"},
		}), "the identity appears")
		reconcile(3)

		var got spiceboxv1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "gatepin"}, &got))
		sa := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSettingsAccepted)
		require.NotNil(t, sa)
		assert.Equal(t, metav1.ConditionFalse, sa.Status)
		assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionImagePinDrifted, sa.Reason)
		assertIdentityWaitEnded(t, &got, spiceboxv1alpha1.ReasonAgentSessionImagePinDrifted)
		err := env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "gatepin-runner"}, &rbacv1.Role{})
		assert.True(t, apierrors.IsNotFound(err), "the start path must stop at the pin gate, before the runner's Role; got: %v", err)
		err = env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "gatepin-runner"}, &corev1.Pod{})
		assert.True(t, apierrors.IsNotFound(err), "no runner pod for a session the pin gate blocks; got: %v", err)
	})
}

// TestMissingAgentIdentityWaitEndsWhenNoLongerRead covers the other way a
// wait ends: the identity never appears, but the class changes so the runner
// no longer reads one (here, the class drops its only ToolBundle). The step-3
// lookup is then skipped entirely, so the condition must be cleared before it,
// or the session would say "does not exist" for an identity it no longer
// needs.
func TestMissingAgentIdentityWaitEndsWhenNoLongerRead(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newReconciler(t, env)
	reconcile := waitOnMissingSessionIdentity(t, env, r, "dropsbundle", nil)

	var ac spiceboxv1alpha1.AgentClass
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "dropsbundle-class"}, &ac))
	ac.Spec.ToolBundles = nil
	require.NoError(t, env.Client.Update(ctx, &ac), "the class drops the bundle that read the identity")
	require.Empty(t, ac.Spec.RunnerAgentIdentity(&spiceboxv1alpha1.AgentSession{Spec: spiceboxv1alpha1.AgentSessionSpec{AgentIdentity: "dropsbundle-id"}},
		spiceboxv1alpha1.IdentityModeAgent), "precondition: the runner now reads no identity")
	reconcile(1)

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "dropsbundle"}, &got))
	cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAgentIdentityResolved)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "a wait on an identity the runner no longer reads is over: %s", cond.Message)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentIdentityResolved, cond.Reason)
}
