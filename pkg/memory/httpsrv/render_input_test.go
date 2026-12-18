package httpsrv_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"
	"github.com/authzed/openagentprimitives/pkg/memory/httpsrv"
	memoryinmem "github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

// newRenderInputServer registers one session token, "mine" for ns1/sess, which
// also holds ns1/extra as a READ scope, beside the two system tokens.
func newRenderInputServer(t *testing.T) (*httptest.Server, artifactstore.Store, *tokens.Registry) {
	t.Helper()
	store := blobstore.NewMem()
	reg := tokens.NewRegistry()
	reg.Set(memory.NamespacedName{Namespace: "ns1", Name: "sess"}, "mine", "", memory.NamespacedName{Namespace: "ns1", Name: "extra"})
	reg.SetChannelsdToken("sys")
	reg.SetWebdToken("web")
	srv := httptest.NewServer(httpsrv.NewHandler(memory.NewLocal(memoryinmem.NewBackend()), reg, httpsrv.WithArtifact(nil, store)))
	t.Cleanup(srv.Close)
	return srv, store, reg
}

func TestRenderInput_StoresUnderTheRendersOwnKey(t *testing.T) {
	srv, store, _ := newRenderInputServer(t)
	ctx := context.Background()
	cl := httpclient.New(srv.URL, "mine")

	page := bytes.Repeat([]byte("x"), int(channelassets.MaxArtifactBytes)) // exactly the limit
	ref, err := cl.UploadRenderInput(ctx, "ns1", "sess", "ar-1", page)
	require.NoError(t, err)
	require.NoError(t, artifactstore.RequireRenderInput(store, "ns1", "sess", "ar-1", artifactstore.Ref(ref)),
		"the issued ref must be the one admission accepts for this render")

	again, err := cl.UploadRenderInput(ctx, "ns1", "sess", "ar-1", []byte("second"))
	require.NoError(t, err)
	assert.Equal(t, ref, again, "a retried upload replaces the same object")
	rc, err := store.Get(ctx, artifactstore.Ref(ref))
	require.NoError(t, err)
	defer rc.Close()
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Equal(t, "second", string(got))
	assert.Equal(t, 1, storeItemCount(t, store))
}

func TestRenderInput_Refusals(t *testing.T) {
	big := strings.Repeat("x", int(channelassets.MaxArtifactBytes)+1)
	cases := []struct {
		name, method, path, token, body string
		chunked                         bool
		want                            int
	}{
		{name: "another session: 401", path: "/render-input/ns1/victim/ar-1", token: "mine", body: "x", want: http.StatusUnauthorized},
		{name: "another namespace: 401", path: "/render-input/ns2/sess/ar-1", token: "mine", body: "x", want: http.StatusUnauthorized},
		{name: "a session the token may only read: 401", path: "/render-input/ns1/extra/ar-1", token: "mine", body: "x", want: http.StatusUnauthorized},
		{name: "channelsd's system token: 401", path: "/render-input/ns1/sess/ar-1", token: "sys", body: "x", want: http.StatusUnauthorized},
		{name: "webd's read-only token: 401", path: "/render-input/ns1/sess/ar-1", token: "web", body: "x", want: http.StatusUnauthorized},
		{name: "no token: 401", path: "/render-input/ns1/sess/ar-1", body: "x", want: http.StatusUnauthorized},
		{name: "encoded slash smuggling another key: 401", path: "/render-input/ns1/sess/a%2fb", token: "mine", body: "x", want: http.StatusUnauthorized},
		{name: "a name no render can have: 400", path: "/render-input/ns1/sess/Not_A_Name", token: "mine", body: "x", want: http.StatusBadRequest},
		{name: "empty body: 400", path: "/render-input/ns1/sess/ar-1", token: "mine", want: http.StatusBadRequest},
		{name: "empty body with no declared length: 400", path: "/render-input/ns1/sess/ar-1", token: "mine", chunked: true, want: http.StatusBadRequest},
		{name: "GET: 405", method: http.MethodGet, path: "/render-input/ns1/sess/ar-1", token: "mine", want: http.StatusMethodNotAllowed},
		{name: "one byte over the limit: 413", path: "/render-input/ns1/sess/ar-1", token: "mine", body: big, want: http.StatusRequestEntityTooLarge},
		{name: "over the limit with no declared length: 413", path: "/render-input/ns1/sess/ar-1", token: "mine", body: big, chunked: true, want: http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, _ := newRenderInputServer(t)
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			var body io.Reader = strings.NewReader(tc.body)
			if tc.chunked {
				body = io.MultiReader(body) // hides the length from the client
			}
			req, err := http.NewRequest(method, srv.URL+tc.path, body)
			require.NoError(t, err)
			if tc.chunked {
				req.ContentLength = -1 // else the client notices an empty body and declares it
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tc.want, resp.StatusCode)
			assert.Zero(t, storeItemCount(t, store), "a refused upload must leave nothing behind, not even a partial object")
		})
	}
}

// uploadStatus posts one small upload as session sess and returns the status.
func uploadStatus(t *testing.T, srv *httptest.Server, token, sess, render string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/render-input/ns1/"+sess+"/"+render, strings.NewReader("x"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode
}

// The store is shared by every session, so one session may not fill it with
// uploads nothing uses. Uploads its renders do use are not held against it.
func TestRenderInput_LimitsUploadsNoRenderUses(t *testing.T) {
	const limit = 16
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	ctx := context.Background()
	store := blobstore.NewMem()
	k8s := fake.NewClientBuilder().WithScheme(scheme).Build()
	reg := tokens.NewRegistry()
	reg.Set(memory.NamespacedName{Namespace: "ns1", Name: "sess"}, "mine", "")
	reg.Set(memory.NamespacedName{Namespace: "ns1", Name: "other"}, "theirs", "")
	srv := httptest.NewServer(httpsrv.NewHandler(memory.NewLocal(memoryinmem.NewBackend()), reg, httpsrv.WithArtifact(k8s, store)))
	t.Cleanup(srv.Close)

	// A session that has rendered well past the limit, as a long one does.
	for i := range 2 * limit {
		name := fmt.Sprintf("ar-used-%d", i)
		ref, err := store.Put(ctx, artifactstore.RenderInputKey("ns1", "sess", name), strings.NewReader("x"))
		require.NoError(t, err)
		require.NoError(t, k8s.Create(ctx, &spiceboxv1alpha1.ArtifactRender{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: name},
			Spec:       spiceboxv1alpha1.ArtifactRenderSpec{PayloadRef: string(ref)},
		}))
	}

	// More than the limit at once: each must see the ones beside it.
	var stored atomic.Int32
	var wg sync.WaitGroup
	for i := range 3 * limit {
		wg.Go(func() {
			switch code := uploadStatus(t, srv, "mine", "sess", fmt.Sprintf("ar-%d", i)); code {
			case http.StatusOK:
				stored.Add(1)
			case http.StatusTooManyRequests:
			default:
				t.Errorf("unexpected status %d", code)
			}
		})
	}
	wg.Wait()
	assert.LessOrEqual(t, int(stored.Load()), limit)
	assert.Equal(t, 2*limit+int(stored.Load()), storeItemCount(t, store), "a refused upload stores nothing")

	// One at a time, the session gets exactly the limit.
	last := ""
	for i := 0; int(stored.Load()) < limit; i++ {
		last = fmt.Sprintf("ar-more-%d", i)
		require.Equal(t, http.StatusOK, uploadStatus(t, srv, "mine", "sess", last))
		stored.Add(1)
	}
	assert.Equal(t, http.StatusTooManyRequests, uploadStatus(t, srv, "mine", "sess", "ar-over"))
	if last != "" {
		assert.Equal(t, http.StatusOK, uploadStatus(t, srv, "mine", "sess", last), "a retry replaces its own upload, so it is never over")
	}
	assert.Equal(t, http.StatusOK, uploadStatus(t, srv, "theirs", "other", "ar-1"), "another session is unaffected")
}

// paddedStore reports each listed object as pad bytes larger than it is, so a
// test can fill a session's byte limit without holding that much in memory.
type paddedStore struct {
	artifactstore.Store
	pad int64
}

func (s paddedStore) List(ctx context.Context, opts artifactstore.ListOpts) ([]artifactstore.Item, string, error) {
	items, next, err := s.Store.List(ctx, opts)
	for i := range items {
		items[i].Size += s.pad
	}
	return items, next, err
}

// uploadSized posts body as session sess, declaring its length unless chunked,
// and returns the status.
func uploadSized(t *testing.T, srv *httptest.Server, sess, render string, body []byte, chunked bool) int {
	t.Helper()
	var r io.Reader = bytes.NewReader(body)
	if chunked {
		r = io.MultiReader(r)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/render-input/ns1/"+sess+"/"+render, r)
	require.NoError(t, err)
	if chunked {
		req.ContentLength = -1
	}
	req.Header.Set("Authorization", "Bearer mine")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode
}

// A render may name each upload, and uploads a render names are not held to
// maxUnclaimedRenderInputs, so the bytes are limited too, claimed or not.
func TestRenderInput_LimitsTheBytesASessionHolds(t *testing.T) {
	const mib = 1 << 20
	// Eight uploads, each listed as 4 MiB under the limit's eighth: the session
	// holds the limit less 4 MiB, all of it named by renders.
	const held = 8
	pad := httpsrv.MaxSessionRenderInputBytes/held - 4*mib/held - 1
	cases := []struct {
		name    string
		render  string
		size    int
		chunked bool
		want    int
	}{
		{name: "up to the limit: stored", render: "ar-new", size: 4 * mib, want: http.StatusOK},
		{name: "one byte over the limit: 429", render: "ar-new", size: 4*mib + 1, want: http.StatusTooManyRequests},
		{name: "replacing an upload it holds: counted once, stored", render: "ar-used-0", size: 4 * mib, want: http.StatusOK},
		{name: "no declared length near the limit: held to the largest upload, 429", render: "ar-new", size: 1, chunked: true, want: http.StatusTooManyRequests},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
			ctx := context.Background()
			mem := blobstore.NewMem()
			k8s := fake.NewClientBuilder().WithScheme(scheme).Build()
			for i := range held {
				name := fmt.Sprintf("ar-used-%d", i)
				ref, err := mem.Put(ctx, artifactstore.RenderInputKey("ns1", "sess", name), strings.NewReader("x"))
				require.NoError(t, err)
				require.NoError(t, k8s.Create(ctx, &spiceboxv1alpha1.ArtifactRender{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: name},
					Spec:       spiceboxv1alpha1.ArtifactRenderSpec{PayloadRef: string(ref)},
				}))
			}
			reg := tokens.NewRegistry()
			reg.Set(memory.NamespacedName{Namespace: "ns1", Name: "sess"}, "mine", "")
			srv := httptest.NewServer(httpsrv.NewHandler(memory.NewLocal(memoryinmem.NewBackend()), reg,
				httpsrv.WithArtifact(k8s, paddedStore{Store: mem, pad: pad})))
			t.Cleanup(srv.Close)

			assert.Equal(t, tc.want, uploadSized(t, srv, "sess", tc.render, bytes.Repeat([]byte("x"), tc.size), tc.chunked))
		})
	}
}

// Right after an operator restart a live session's token may not be registered
// yet. A 401 would be final for the runner, so it must hear "retry".
func TestRenderInput_RegistryRestoring_IsRetryable(t *testing.T) {
	srv, _, reg := newRenderInputServer(t)
	reg.BeginRestore()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/render-input/ns1/not-yet/ar-1", strings.NewReader("x"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer unknown-so-far")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}
