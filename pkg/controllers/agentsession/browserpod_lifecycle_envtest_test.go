//go:build integration

// Integration tests for the browser-toolbox reconcile paths that keep a
// session's browser state consistent over its life: a class dropping its last
// browser, a transient apiserver error or a deleted toolbox under a live
// session, and per-session
// object names that collide with another session's.
package agentsession_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// podGetFailingClient fails every Get of one named pod with a 503, standing in
// for an apiserver blip. Everything else goes to the real client.
type podGetFailingClient struct {
	client.Client
	podName string
}

func (c podGetFailingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Pod); ok && key.Name == c.podName {
		return apierrors.NewServiceUnavailable("apiserver blip")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// startBrowserSession creates a toolbox, a Valid class referencing it, and a
// session, then reconciles until the browser pod exists. When running is set
// the session is seeded as one whose runner has already run.
func startBrowserSession(t *testing.T, ctx context.Context, env *testenv.Env, r *agentsession.Reconciler, sessName, className, box string, running bool) *spiceboxv1alpha1.AgentSession {
	t.Helper()
	require.NoError(t, env.Client.Create(ctx, browserToolbox(box, "example.com")), "create BrowserToolbox")
	ac := classWithBrowsers(className, spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: box})
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)
	sess := validSession(sessName, className)
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
	if running {
		var live spiceboxv1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &live))
		meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
			Type:   string(spiceboxv1alpha1.AgentSessionConditionRunnerReady),
			Status: metav1.ConditionTrue,
			Reason: "RunnerReady",
		})
		require.NoError(t, env.Client.Status().Update(ctx, &live), "seed RunnerReady")
	}
	reconcileToWork(t, ctx, r, sessName)
	return sess
}

func browserSessionState(t *testing.T, ctx context.Context, env *testenv.Env, name string) spiceboxv1alpha1.AgentSession {
	t.Helper()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, &got))
	return got
}

// TestReconcileBrowser_RemovingLastRefClearsResolvedStatus: a class that drops
// its last browser ref must clear status.resolvedBrowserToolboxes along with
// reaping the pod, or a woken runner would try to reach a pod that is gone
// with a token its Role no longer lets it read.
func TestReconcileBrowser_RemovingLastRefClearsResolvedStatus(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	sess := startBrowserSession(t, ctx, env, r, "s-browser-dropref", "ac-browser-dropref", "btb-dropref", false)
	podName := agentsession.BrowserPodName(sess, "btb-dropref")
	setBrowserPodReady(t, ctx, env, podName)
	reconcileToWork(t, ctx, r, "s-browser-dropref")
	require.Len(t, browserSessionState(t, ctx, env, "s-browser-dropref").Status.ResolvedBrowserToolboxes, 1, "precondition: the browser is resolved")

	var ac spiceboxv1alpha1.AgentClass
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "ac-browser-dropref"}, &ac))
	ac.Spec.BrowserToolboxes = nil
	require.NoError(t, env.Client.Update(ctx, &ac), "drop the class's last browser ref")
	markValid(t, env, &ac)

	reconcileToWork(t, ctx, r, "s-browser-dropref")

	assert.Empty(t, browserSessionState(t, ctx, env, "s-browser-dropref").Status.ResolvedBrowserToolboxes,
		"the resolved browser entries are cleared with the last ref")
	var pod corev1.Pod
	err := env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: podName}, &pod)
	assert.True(t, apierrors.IsNotFound(err), "the orphaned browser pod is reaped, got %v", err)
}

// TestReconcileBrowser_TransientErrorDoesNotFailRunningSession: an apiserver
// blip while reconciling the browser pod of a session that is already serving
// is retried, not turned into a terminal failure.
func TestReconcileBrowser_TransientErrorDoesNotFailRunningSession(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	sess := startBrowserSession(t, ctx, env, r, "s-browser-blip", "ac-browser-blip", "btb-blip", true)
	podName := agentsession.BrowserPodName(sess, "btb-blip")

	r.Client = podGetFailingClient{Client: env.Client, podName: podName}

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
	require.Error(t, err, "the transient error is returned so controller-runtime retries")
	assert.Contains(t, err.Error(), "apiserver blip")

	got := browserSessionState(t, ctx, env, "s-browser-blip")
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "a running session is not failed by a transient error")
	assert.Empty(t, got.Status.FailureReason)
}

// TestReconcileBrowser_DeletedToolboxDoesNotFailRunningSession: the toolbox
// watch re-reconciles a session the moment its BrowserToolbox is deleted, while
// the AgentClass may still read Valid=True. A session with a runner must get the
// error back for a retry, not a terminal BrowserToolboxBootFailed.
func TestReconcileBrowser_DeletedToolboxDoesNotFailRunningSession(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	sess := startBrowserSession(t, ctx, env, r, "s-browser-tbdel", "ac-browser-tbdel", "btb-tbdel", true)
	require.NoError(t, env.Client.Delete(ctx, browserToolbox("btb-tbdel", "example.com")), "delete the BrowserToolbox")

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
	require.Error(t, err, "the missing toolbox is returned so controller-runtime retries")
	assert.Contains(t, err.Error(), "missing in namespace")

	got := browserSessionState(t, ctx, env, "s-browser-tbdel")
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "a running session is not failed by a toolbox delete")
	assert.Empty(t, got.Status.FailureReason)
}

// TestReconcileBrowser_NameCollisionWithAnotherSessionIsRefused: the
// per-session browser names are plain concatenations, so session "scol" with
// ref "bx-browser-by" and session "scol-browser-bx" with ref "by" share every
// object name. The second session must refuse to adopt the first one's token
// and pod rather than drive its Chrome.
func TestReconcileBrowser_NameCollisionWithAnotherSessionIsRefused(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	first := startBrowserSession(t, ctx, env, r, "scol", "ac-scol", "bx-browser-by", false)
	second := validSession("scol-browser-bx", "ac-scol-second")
	require.Equal(t, agentsession.BrowserPodName(first, "bx-browser-by"), agentsession.BrowserPodName(second, "by"),
		"precondition: the two sessions' browser names collide")

	secKey := types.NamespacedName{Namespace: "default", Name: agentsession.BrowserTokenSecretName(first, "bx-browser-by")}
	podKey := types.NamespacedName{Namespace: "default", Name: agentsession.BrowserPodName(first, "bx-browser-by")}
	var secBefore corev1.Secret
	require.NoError(t, env.Client.Get(ctx, secKey, &secBefore))
	var podBefore corev1.Pod
	require.NoError(t, env.Client.Get(ctx, podKey, &podBefore))

	require.NoError(t, env.Client.Create(ctx, browserToolbox("by", "example.com")), "create second BrowserToolbox")
	ac := classWithBrowsers("ac-scol-second", spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: "by"})
	require.NoError(t, env.Client.Create(ctx, ac))
	markValid(t, env, ac)
	require.NoError(t, env.Client.Create(ctx, second))
	reconcileToWork(t, ctx, r, "scol-browser-bx")

	got := browserSessionState(t, ctx, env, "scol-browser-bx")
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "a collision is refused, not adopted")
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBrowserBootFailed, got.Status.FailureReason)
	assert.Empty(t, got.Status.ResolvedBrowserToolboxes, "nothing of the other session's browser reaches this one's status")

	var secAfter corev1.Secret
	require.NoError(t, env.Client.Get(ctx, secKey, &secAfter))
	assert.Equal(t, secBefore.ResourceVersion, secAfter.ResourceVersion, "the first session's token Secret is untouched")
	assert.Equal(t, first.Name, metav1.GetControllerOf(&secAfter).Name)
	var podAfter corev1.Pod
	require.NoError(t, env.Client.Get(ctx, podKey, &podAfter))
	assert.Equal(t, podBefore.UID, podAfter.UID, "the first session's browser pod is untouched")
}

// TestReconcileBrowser_LeftoverFromDeletedSessionIsRetried: a session
// recreated under the same name before garbage collection reaped the old one's
// token Secret waits for it rather than failing or adopting it.
func TestReconcileBrowser_LeftoverFromDeletedSessionIsRetried(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	require.NoError(t, env.Client.Create(ctx, browserToolbox("btb-leftover", "example.com")))
	ac := classWithBrowsers("ac-browser-leftover", spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: "btb-leftover"})
	require.NoError(t, env.Client.Create(ctx, ac))
	markValid(t, env, ac)

	sess := validSession("s-browser-leftover", "ac-browser-leftover")
	gvk := schema.GroupVersionKind{Group: spiceboxv1alpha1.SchemeBuilder.GroupVersion.Group, Version: spiceboxv1alpha1.SchemeBuilder.GroupVersion.Version, Kind: "AgentSession"}
	controller := true
	leftover := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      agentsession.BrowserTokenSecretName(sess, "btb-leftover"),
			Labels:    map[string]string{"agentprimitives.authzed.com/agentsession": sess.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind,
				Name: sess.Name, UID: types.UID("uid-of-a-deleted-session"), Controller: &controller,
			}},
		},
		Data: map[string][]byte{"token": []byte("old-token")},
	}
	require.NoError(t, env.Client.Create(ctx, leftover))
	require.NoError(t, env.Client.Create(ctx, sess))

	var lastErr error
	for i := 0; i < 4; i++ {
		_, lastErr = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
	}
	require.Error(t, lastErr, "the reconcile retries while the leftover awaits garbage collection")
	assert.Contains(t, lastErr.Error(), "garbage collection")

	got := browserSessionState(t, ctx, env, "s-browser-leftover")
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "a pending garbage collection does not fail the session")
	assert.Empty(t, got.Status.ResolvedBrowserToolboxes)
}
