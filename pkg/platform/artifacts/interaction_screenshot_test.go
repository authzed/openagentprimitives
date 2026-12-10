package artifacts_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

const shotPNG = "\x89PNG\r\n\x1a\nDISTINCTIVE-PIXELS"

func shotFixture(t *testing.T, objs ...client.Object) (client.Client, *blobstore.Store) {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(s))
	store := blobstore.NewMem()
	t.Cleanup(func() { _ = store.Close() })
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(), store
}

func liveSession() *spiceboxv1alpha1.AgentSession {
	return &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s", UID: "uid-s"}}
}

func storedKeys(t *testing.T, store *blobstore.Store) []string {
	t.Helper()
	items, _, err := store.List(context.Background(), artifactstore.ListOpts{})
	require.NoError(t, err)
	keys := []string{}
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	return keys
}

func TestStoreInteractionScreenshot_BytesOnlyInTheStoreUnderTheSession(t *testing.T) {
	c, store := shotFixture(t, liveSession())
	require.NoError(t, artifacts.StoreInteractionScreenshot(context.Background(), c, store, "ns", "s", "req-1", []byte(shotPNG)))

	var list spiceboxv1alpha1.ArtifactRenderList
	require.NoError(t, c.List(context.Background(), &list))
	require.Len(t, list.Items, 1)
	cr := list.Items[0]
	assert.True(t, artifacts.IsInteractionScreenshotFor(&cr, "s", "req-1"))
	assert.Equal(t, "uid-s", string(cr.OwnerReferences[0].UID), "owned by the live session, so deleted with it")
	assert.Nil(t, cr.Spec.Payload, "no inline bytes")
	crJSON, err := json.Marshal(cr)
	require.NoError(t, err)
	assert.NotContains(t, string(crJSON), "DISTINCTIVE", "the image never appears in the cluster object")

	keys := storedKeys(t, store)
	require.Len(t, keys, 1)
	assert.True(t, strings.HasPrefix(keys[0], "ns/s/interaction-screenshot/"), "under the session's own prefix: %s", keys[0])
	rc, err := store.Get(context.Background(), artifactstore.Ref(cr.Spec.PayloadRef))
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, shotPNG, string(got))
}

func TestStoreInteractionScreenshot_Refusals(t *testing.T) {
	t.Run("session gone: refused, nothing stored", func(t *testing.T) {
		c, store := shotFixture(t)
		err := artifacts.StoreInteractionScreenshot(context.Background(), c, store, "ns", "s", "req-1", []byte(shotPNG))
		assert.ErrorIs(t, err, artifacts.ErrInteractionScreenshotNoSession)
		assert.Empty(t, storedKeys(t, store))
	})
	t.Run("second screenshot for one request: refused, nothing more stored", func(t *testing.T) {
		c, store := shotFixture(t, liveSession())
		require.NoError(t, artifacts.StoreInteractionScreenshot(context.Background(), c, store, "ns", "s", "req-1", []byte(shotPNG)))
		err := artifacts.StoreInteractionScreenshot(context.Background(), c, store, "ns", "s", "req-1", []byte(shotPNG))
		assert.ErrorIs(t, err, artifacts.ErrInteractionScreenshotExists)
		assert.Len(t, storedKeys(t, store), 1)
	})
	t.Run("recording fails: the stored bytes are deleted, never left unowned", func(t *testing.T) {
		s := runtime.NewScheme()
		require.NoError(t, spiceboxv1alpha1.AddToScheme(s))
		store := blobstore.NewMem()
		t.Cleanup(func() { _ = store.Close() })
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(liveSession()).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return errors.New("create refused")
			},
		}).Build()
		err := artifacts.StoreInteractionScreenshot(context.Background(), c, store, "ns", "s", "req-1", []byte(shotPNG))
		assert.Error(t, err)
		assert.Empty(t, storedKeys(t, store))
	})
}

// Two stores for the same request racing each other — both pass the
// existence check before either creates — must leave exactly one render and
// one stored image.
func TestStoreInteractionScreenshot_ConcurrentStoresKeepOne(t *testing.T) {
	for i := 0; i < 20; i++ {
		c, store := shotFixture(t, liveSession())
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for j := range errs {
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				errs[j] = artifacts.StoreInteractionScreenshot(context.Background(), c, store, "ns", "s", "req-1", []byte(shotPNG))
			}(j)
		}
		wg.Wait()
		ok := 0
		for _, err := range errs {
			if err == nil {
				ok++
			} else {
				assert.ErrorIs(t, err, artifacts.ErrInteractionScreenshotExists)
			}
		}
		assert.Equal(t, 1, ok, "exactly one store wins")
		var list spiceboxv1alpha1.ArtifactRenderList
		require.NoError(t, c.List(context.Background(), &list))
		assert.Len(t, list.Items, 1, "one render")
		assert.Len(t, storedKeys(t, store), 1, "one stored image; the losers' bytes are deleted")
	}
}
