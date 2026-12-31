package artifactrender_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// A finished widget render is deleted only when its own session positively
// shows another artifact under the same key, and only after the grace.
func TestReconcile_ReplacedWidgetRender(t *testing.T) {
	const grace = 5 * time.Minute
	ago := func(d time.Duration) *metav1.Time { at := metav1.NewTime(time.Now().Add(-d)); return &at }
	current := func(id, key string, at *metav1.Time) []spiceboxv1alpha1.WidgetRef {
		return []spiceboxv1alpha1.WidgetRef{{ArtifactID: "unrelated"}, {ArtifactID: id, Key: key, RecordedAt: at}}
	}
	cases := []struct {
		name    string
		key     string
		widgets []spiceboxv1alpha1.WidgetRef
		created time.Duration // age of the render
		sessUID string        // live session UID; default matches the owner
		noSess  bool
		deleted bool
		waits   bool
	}{
		{name: "replaced before the grace ran out: kept and looked at again", key: "k", widgets: current("new", "k", ago(time.Minute)), created: time.Hour, waits: true},
		{name: "replaced longer ago than the grace: deleted", key: "k", widgets: current("new", "k", ago(2*grace)), created: time.Hour, deleted: true},
		// The runner creates a render before it records it, so the newest
		// render briefly looks like the one that was replaced.
		{name: "just created, session still names the previous one: kept", key: "k", widgets: current("previous", "k", ago(24*time.Hour)), created: time.Second, waits: true},
		{name: "still the one shown: kept", key: "k", widgets: current("mine", "k", ago(2*grace)), created: time.Hour},
		{name: "another key was replaced: kept", key: "k", widgets: current("new", "other", ago(2*grace)), created: time.Hour},
		{name: "nothing recorded under its key: kept", key: "k", created: time.Hour},
		{name: "no key: kept though it is not listed", widgets: current("new", "", nil), created: time.Hour},
		{name: "session recreated under the same name: kept", key: "k", widgets: current("new", "k", ago(2*grace)), created: time.Hour, sessUID: "another"},
		{name: "session gone: left to its owner's cleanup", key: "k", created: time.Hour, noSess: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
			store := blobstore.NewMem()
			out, err := store.Put(ctx, "artifactrender/ns/ar/out", strings.NewReader("<p>old</p>"))
			require.NoError(t, err)

			cr := artifacts.NewRender("ar", "ns", "sess", "uid-1", "mine", spiceboxv1alpha1.ArtifactRenderSpec{Kind: "mcpui"}, nil)
			if tc.key != "" {
				cr.Labels[artifacts.LabelWidgetKey] = tc.key
			}
			cr.CreationTimestamp = *ago(tc.created)
			cr.Finalizers = []string{spiceboxv1alpha1.FinalizerArtifactRender}
			cr.Status.Phase = spiceboxv1alpha1.ArtifactRenderPhaseReady
			cr.Status.OutputRef = string(out)
			objs := []client.Object{cr}
			if !tc.noSess {
				sess := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: "ns", UID: "uid-1"}}
				if tc.sessUID != "" {
					sess.UID = "another"
				}
				sess.Status.ActiveWidgets = tc.widgets
				objs = append(objs, sess)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(objs...).Build()
			r := &artifactrender.Reconciler{Client: c, Store: store, ReplacedWidgetGrace: grace}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cr)}

			res, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, tc.waits, res.RequeueAfter > 0, "requeueAfter=%s", res.RequeueAfter)
			assert.LessOrEqual(t, res.RequeueAfter, grace)
			_, err = r.Reconcile(ctx, req) // finalizes a deleted render
			require.NoError(t, err)

			err = c.Get(ctx, req.NamespacedName, &spiceboxv1alpha1.ArtifactRender{})
			exists, serr := store.Exists(ctx, out)
			require.NoError(t, serr)
			if tc.deleted {
				assert.True(t, apierrors.IsNotFound(err), "the render must be gone, got err=%v", err)
				assert.False(t, exists, "its stored page must go with it")
			} else {
				assert.NoError(t, err)
				assert.True(t, exists)
			}
		})
	}
}

// A dashboard refreshed every minute replaces its page again before the grace of
// the page before has run out. Each page's grace runs from its OWN replacement,
// so the later ones must not keep it alive.
func TestReconcile_ReplacedWidgetRender_LaterReplacementsDoNotExtendTheGrace(t *testing.T) {
	const grace = 5 * time.Minute
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	start := time.Now().Truncate(time.Second)

	cr := artifacts.NewRender("ar", "ns", "sess", "uid-1", "first", spiceboxv1alpha1.ArtifactRenderSpec{Kind: "mcpui"}, nil)
	cr.Labels[artifacts.LabelWidgetKey] = "k"
	cr.CreationTimestamp = metav1.NewTime(start.Add(-time.Hour))
	cr.Finalizers = []string{spiceboxv1alpha1.FinalizerArtifactRender}
	cr.Status.Phase = spiceboxv1alpha1.ArtifactRenderPhaseReady
	sess := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: "ns", UID: "uid-1"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, sess).WithStatusSubresource(cr, sess).Build()
	r := &artifactrender.Reconciler{Client: c, Store: blobstore.NewMem(), ReplacedWidgetGrace: grace}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cr)}
	show := func(id string, at time.Time) {
		recorded := metav1.NewTime(at)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sess), sess))
		sess.Status.ActiveWidgets = []spiceboxv1alpha1.WidgetRef{{ArtifactID: id, Key: "k", RecordedAt: &recorded}}
		require.NoError(t, c.Status().Update(ctx, sess))
	}

	show("second", start.Add(-4*time.Minute))
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.InDelta(t, time.Minute, res.RequeueAfter, float64(10*time.Second))

	show("third", start)
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Greater(t, res.RequeueAfter, time.Duration(0), "not deleted early either")
	assert.InDelta(t, time.Minute, res.RequeueAfter, float64(10*time.Second), "the grace must still end a minute from now")
}
