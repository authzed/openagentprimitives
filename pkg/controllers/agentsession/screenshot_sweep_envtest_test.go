//go:build integration

// pkg/controllers/agentsession/screenshot_sweep_envtest_test.go
//
// The AgentSession finalizer sweeps the session's stored interaction
// screenshots from the artifact store, best-effort: bytes no render recorded
// (an operator that crashed between storing and recording them) are deleted
// with the session, another session's are untouched, and a store that fails
// never keeps the finalizer on.
package agentsession_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// failingStore wraps a store and fails every List or every Delete.
type failingStore struct {
	artifactstore.Store
	failList, failDelete bool
}

func (f *failingStore) List(ctx context.Context, opts artifactstore.ListOpts) ([]artifactstore.Item, string, error) {
	if f.failList {
		return nil, "", errors.New("store unreachable")
	}
	return f.Store.List(ctx, opts)
}

func (f *failingStore) Delete(ctx context.Context, ref artifactstore.Ref) error {
	if f.failDelete {
		return errors.New("store unreachable")
	}
	return f.Store.Delete(ctx, ref)
}

func TestFinalize_SweepsStoredInteractionScreenshots(t *testing.T) {
	cases := []struct {
		name          string
		failList      bool
		failDelete    bool
		wantOwnSwept  bool
		sessionSuffix string
	}{
		{name: "store answers: the session's screenshots are deleted, nothing else is", wantOwnSwept: true, sessionSuffix: "ok"},
		{name: "list fails: nothing is deleted, the finalizer still comes off", failList: true, sessionSuffix: "listfail"},
		{name: "delete fails: the screenshots stay, the finalizer still comes off", failDelete: true, sessionSuffix: "delfail"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.Shared(t)
			ctx := memory.WithSystemApproval(context.Background(), "test")
			mem := blobstore.NewMem()
			r := newReconciler(t, env)
			r.ArtifactStore = &failingStore{Store: mem, failList: tc.failList, failDelete: tc.failDelete}

			className := "ac-shot-" + tc.sessionSuffix
			sessName := "sess-shot-" + tc.sessionSuffix
			ac := validClass(className)
			require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
			markValid(t, env, ac)
			sess := validSession(sessName, className)
			require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")
			for i := 0; i < 4; i++ {
				_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
			}

			put := func(key string) artifactstore.Ref {
				ref, err := mem.Put(ctx, key, strings.NewReader("png"))
				require.NoError(t, err)
				return ref
			}
			own := []artifactstore.Ref{
				put(artifacts.InteractionScreenshotKey("default", sessName, "orphan-1")),
				put(artifacts.InteractionScreenshotKey("default", sessName, "orphan-2")),
			}
			other := put(artifacts.InteractionScreenshotKey("default", sessName+"-other", "kept"))
			unrelated := put("default/" + sessName + "/out/report.html")

			var fresh spiceboxv1alpha1.AgentSession
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh))
			require.NoError(t, env.Client.Delete(ctx, &fresh), "delete AgentSession")
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)})
			require.NoError(t, err, "a sweep failure must never fail finalization")

			for _, ref := range own {
				exists, err := mem.Exists(ctx, ref)
				require.NoError(t, err)
				assert.Equal(t, !tc.wantOwnSwept, exists, "own screenshot %s", ref)
			}
			for _, ref := range []artifactstore.Ref{other, unrelated} {
				exists, err := mem.Exists(ctx, ref)
				require.NoError(t, err)
				assert.True(t, exists, "%s is outside the session's screenshot prefix and must be kept", ref)
			}

			var gone spiceboxv1alpha1.AgentSession
			err = env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &gone)
			if err == nil {
				assert.NotContains(t, gone.Finalizers, spiceboxv1alpha1.FinalizerAgentSession, "the finalizer comes off")
			} else {
				assert.True(t, apierrors.IsNotFound(err), "the session is gone once its finalizer comes off: %v", err)
			}
		})
	}
}
