//go:build integration

package artifactrender_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	_ "github.com/authzed/openagentprimitives/pkg/channels/channelassets/mcpui"
	"github.com/authzed/openagentprimitives/pkg/controllers/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// Nothing touches a replaced render itself: what changes is its session's
// status. So this runs a real manager and writes only what a runner writes, to
// show that the session update is what gets the old render deleted. The other
// session's render carries the same key and must be left alone.
func TestReplacedWidget_SessionStatusUpdateDeletesTheOldRender(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	env := testenv.Shared(t)
	c := env.Client
	const ns, key = "widget-replaced", "samekey"
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))

	mgr, err := ctrl.NewManager(env.Cfg, ctrl.Options{
		Scheme:  c.Scheme(),
		Metrics: metricsserver.Options{BindAddress: "0"},
		Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{ns: {}}},
	})
	require.NoError(t, err)
	store := blobstore.NewMem()
	// A new render looks replaced until show records it, so the grace must outlast
	// that on a slow machine. Creation times are cut to the second, which takes up
	// to one more off it.
	const grace = 10 * time.Second
	require.NoError(t, (&artifactrender.Reconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Store: store, ReplacedWidgetGrace: grace,
	}).SetupWithManager(mgr))
	go func() { assert.NoError(t, mgr.Start(ctx)) }()

	newSession := func(name string) *spiceboxv1alpha1.AgentSession {
		sess := &spiceboxv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "demo-class", Prompt: spiceboxv1alpha1.PromptSource{Inline: "hi"}},
		}
		require.NoError(t, c.Create(ctx, sess))
		return sess
	}
	// show does what the runner does for one widget: render it, wait, record it.
	show := func(sess *spiceboxv1alpha1.AgentSession, id string) *spiceboxv1alpha1.ArtifactRender {
		t.Helper()
		cr := artifacts.NewRender("ar-"+id, ns, sess.Name, sess.UID, id,
			spiceboxv1alpha1.ArtifactRenderSpec{Kind: "mcpui", Payload: []byte("<p>" + id + "</p>"), TimeoutSeconds: 30}, nil)
		cr.Labels[artifacts.LabelWidgetKey] = key
		require.NoError(t, c.Create(ctx, cr))
		require.Eventually(t, func() bool {
			return c.Get(ctx, client.ObjectKeyFromObject(cr), cr) == nil && cr.Status.Phase == spiceboxv1alpha1.ArtifactRenderPhaseReady
		}, 30*time.Second, 50*time.Millisecond, "render %s must become Ready", id)
		now := metav1.Now()
		require.NoError(t, runner.NewStatusPatcher(c, client.ObjectKeyFromObject(sess)).
			AppendActiveWidget(ctx, spiceboxv1alpha1.WidgetRef{ArtifactID: id, Key: key, RecordedAt: &now}))
		return cr
	}

	mine, other := newSession("mine"), newSession("other")
	theirs := show(other, "theirs")
	first := show(mine, "first")
	second := show(mine, "second")

	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(first), &spiceboxv1alpha1.ArtifactRender{}))
	}, grace+30*time.Second, 50*time.Millisecond, "the replaced render must be deleted")
	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(second), &spiceboxv1alpha1.ArtifactRender{}), "the one now shown stays")
	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(theirs), &spiceboxv1alpha1.ArtifactRender{}), "another session's stays, same key or not")
}
