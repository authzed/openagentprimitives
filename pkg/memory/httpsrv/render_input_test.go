package httpsrv_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
