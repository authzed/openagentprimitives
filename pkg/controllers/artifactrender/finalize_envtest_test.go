//go:build integration

package artifactrender_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// The API server bumps metadata.generation when it marks an object with
// finalizers as deleting, so the PayloadRefInScope record finalize relies on is
// always one generation behind by the time finalize reads it. The fake client
// does not do that, so only a real API server can show that a verified payload
// is still recognised, and deleted, after its session is gone.
func TestFinalize_RealAPIServer_DeletesVerifiedPayloadRef(t *testing.T) {
	cases := []struct {
		name string
		ns   string
		// preexisting marks the render Ready before its first reconcile, as an
		// operator that predates the scope check would have left it.
		preexisting bool
	}{
		{name: "rendered by this operator: payload deleted after its session is gone", ns: "render-finalize-new"},
		{name: "backfilled after an upgrade: payload deleted after its session is gone", ns: "render-finalize-backfill", preexisting: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := testenv.Shared(t).Client
			require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tc.ns}}))
			sess := &spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: "sess", Namespace: tc.ns},
				Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "demo-class", Prompt: spiceboxv1alpha1.PromptSource{Inline: "hi"}},
			}
			require.NoError(t, c.Create(ctx, sess))

			store := blobstore.NewMem()
			ref, err := store.Put(ctx, tc.ns+"/sess/workshop-draft-render/a.html", strings.NewReader("<h1>hi</h1>"))
			require.NoError(t, err)
			cr := artifacts.NewRender("ar", tc.ns, sess.Name, sess.UID, "artifact-1",
				spiceboxv1alpha1.ArtifactRenderSpec{Kind: "html", PayloadRef: string(ref), TimeoutSeconds: 30}, nil)
			require.NoError(t, c.Create(ctx, cr))
			if tc.preexisting {
				cr.Status.Phase = spiceboxv1alpha1.ArtifactRenderPhaseReady
				require.NoError(t, c.Status().Update(ctx, cr))
			}

			r := &artifactrender.Reconciler{Client: c, APIReader: c, Store: store}
			key := client.ObjectKeyFromObject(cr)
			reconcileOnce := func() {
				t.Helper()
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
			}
			reconcileOnce() // adds the finalizer
			reconcileOnce() // renders, or backfills the record
			var verified spiceboxv1alpha1.ArtifactRender
			require.NoError(t, c.Get(ctx, key, &verified))
			require.True(t, meta.IsStatusConditionTrue(verified.Status.Conditions, spiceboxv1alpha1.ArtifactRenderConditionPayloadRefInScope),
				"precondition: the payloadRef was verified while the session was live; status=%+v", verified.Status)

			// envtest runs no garbage collector, so delete in the order it would.
			require.NoError(t, c.Delete(ctx, sess))
			require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(sess), &spiceboxv1alpha1.AgentSession{})),
				"precondition: the session is gone")
			require.NoError(t, c.Delete(ctx, &verified))
			var deleting spiceboxv1alpha1.ArtifactRender
			require.NoError(t, c.Get(ctx, key, &deleting))
			require.Equal(t, verified.Generation+1, deleting.Generation, "precondition: the API server bumps generation on delete")
			reconcileOnce() // finalizes

			exists, err := store.Exists(ctx, ref)
			require.NoError(t, err)
			assert.False(t, exists, "a verified payload must not outlive its render")
			assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &deleting)), "the finalizer must come off")
		})
	}
}
