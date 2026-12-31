package artifactrender_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/authzed/openagentprimitives/pkg/controllers/artifactrender"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// agedStore reports every object as age old.
type agedStore struct {
	artifactstore.Store
	age time.Duration
}

func (s agedStore) List(ctx context.Context, opts artifactstore.ListOpts) ([]artifactstore.Item, string, error) {
	items, next, err := s.Store.List(ctx, opts)
	for i := range items {
		items[i].CreatedAt = time.Now().Add(-s.age)
	}
	return items, next, err
}

func TestInputSweeper(t *testing.T) {
	uploaded := artifactstore.RenderInputKey("ns1", "sess", "ar-1")
	cases := []struct {
		name        string
		key         string
		age         time.Duration
		renderRef   string // payloadRef of an existing render ns1/ar-1; "" means no such render
		getErr      error
		wantDeleted bool
	}{
		{name: "its render was never created: deleted", key: uploaded, age: 2 * time.Hour, wantDeleted: true},
		{name: "a render uses it: kept", key: uploaded, age: 48 * time.Hour, renderRef: "mem://" + uploaded},
		{name: "a render of that name uses something else: deleted", key: uploaded, age: 2 * time.Hour, renderRef: "mem://other", wantDeleted: true},
		{name: "just uploaded, so its render may still be coming: kept", key: uploaded, age: time.Minute},
		{name: "the render cannot be read: kept", key: uploaded, age: 2 * time.Hour, getErr: errors.New("api server down")},
		{name: "any other artifact: never touched", key: "ns1/sess/tc-uid/stdout", age: 48 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mem := blobstore.NewMem()
			ref, err := mem.Put(ctx, tc.key, strings.NewReader("bytes"))
			require.NoError(t, err)
			b := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.getErr != nil {
						return tc.getErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			if tc.renderRef != "" {
				b = b.WithObjects(ownedRender("ar-1", tc.renderRef, sessionOwner("sess", "uid-sess")))
			}
			deleted, err := (&artifactrender.InputSweeper{Reader: b.Build(), Store: agedStore{mem, tc.age}}).Sweep(ctx)
			if tc.getErr != nil {
				assert.ErrorIs(t, err, tc.getErr, "a skipped upload must be reported")
			} else {
				assert.NoError(t, err)
			}
			exists, err := mem.Exists(ctx, ref)
			require.NoError(t, err)
			assert.Equal(t, tc.wantDeleted, !exists)
			assert.Equal(t, tc.wantDeleted, deleted == 1)
		})
	}
}

// Deleting while paging must not skip objects on later pages.
func TestInputSweeper_MoreThanOnePage(t *testing.T) {
	ctx := context.Background()
	mem := blobstore.NewMem()
	const n = 250
	for i := range n {
		_, err := mem.Put(ctx, artifactstore.RenderInputKey("ns1", "sess", "ar-"+strings.Repeat("x", i+1)), strings.NewReader("b"))
		require.NoError(t, err)
	}
	c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).Build()
	deleted, err := (&artifactrender.InputSweeper{Reader: c, Store: agedStore{mem, 2 * time.Hour}}).Sweep(ctx)
	require.NoError(t, err)
	assert.Equal(t, n, deleted)
}
