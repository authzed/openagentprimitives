package httpsrv_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/authzed/openagentprimitives/pkg/memory/httpclient"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/httpsrv"
	memoryinmem "github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/tokens"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

const screenshotPNG = "\x89PNG\r\n\x1a\nPIXELS"

func newScreenshotServer(t *testing.T) (*httptest.Server, client.Client, *blobstore.Store) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "sess1", UID: "uid-1"}},
		&spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "sess2", UID: "uid-2"}},
	).Build()
	store := blobstore.NewMem()
	t.Cleanup(func() { _ = store.Close() })
	reg := tokens.NewRegistry()
	reg.SetChannelsdToken("tok-channelsd")
	reg.SetWebdToken("tok-webd")
	reg.Set(memory.NamespacedName{Namespace: "ns1", Name: "sess1"}, "tok-sess1", "")
	reg.Set(memory.NamespacedName{Namespace: "ns1", Name: "sess2"}, "tok-sess2", "",
		memory.NamespacedName{Namespace: "ns1", Name: "sess1"}) // sess2 may READ sess1's scope
	srv := httptest.NewServer(httpsrv.NewHandler(memory.NewLocal(memoryinmem.NewBackend()), reg, httpsrv.WithArtifact(c, store)))
	t.Cleanup(srv.Close)
	return srv, c, store
}

func postScreenshot(t *testing.T, srv *httptest.Server, path, bearer, ctype string, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(body))
	require.NoError(t, err)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", ctype)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestInteractionScreenshotRoute(t *testing.T) {
	const path = "/interaction-screenshot/ns1/sess1?request=req-1"
	cases := []struct {
		name   string
		path   string
		bearer string
		ctype  string
		body   string
		want   int
		stored bool
	}{
		{name: "the session's own token: stored", bearer: "tok-sess1", want: http.StatusNoContent, stored: true},
		{name: "another session's token, even one that may read this scope: refused", bearer: "tok-sess2", want: http.StatusUnauthorized},
		{name: "channelsd's token: refused", bearer: "tok-channelsd", want: http.StatusUnauthorized},
		{name: "webd's token: refused", bearer: "tok-webd", want: http.StatusUnauthorized},
		{name: "no token: refused", want: http.StatusUnauthorized},
		{name: "not a PNG: refused", bearer: "tok-sess1", body: "<svg/>", want: http.StatusBadRequest},
		{name: "wrong content type: refused", bearer: "tok-sess1", ctype: "image/svg+xml", want: http.StatusUnsupportedMediaType},
		{name: "no request ref: refused", bearer: "tok-sess1", path: "/interaction-screenshot/ns1/sess1", want: http.StatusBadRequest},
		{name: "traversal in the path: refused", bearer: "tok-sess1", path: "/interaction-screenshot/ns1/sess1%2f..%2fsess2?request=r", want: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, c, store := newScreenshotServer(t)
			p, ct, body := path, "image/png", screenshotPNG
			if tc.path != "" {
				p = tc.path
			}
			if tc.ctype != "" {
				ct = tc.ctype
			}
			if tc.body != "" {
				body = tc.body
			}
			assert.Equal(t, tc.want, postScreenshot(t, srv, p, tc.bearer, ct, []byte(body)))

			var renders spiceboxv1alpha1.ArtifactRenderList
			require.NoError(t, c.List(context.Background(), &renders))
			items, _, err := store.List(context.Background(), artifactstore.ListOpts{})
			require.NoError(t, err)
			if tc.stored {
				require.Len(t, renders.Items, 1)
				assert.Nil(t, renders.Items[0].Spec.Payload, "a reference, never inline bytes")
				require.Len(t, items, 1)
				assert.Contains(t, items[0].Key, "ns1/sess1/interaction-screenshot/")
			} else {
				assert.Empty(t, renders.Items)
				assert.Empty(t, items)
			}
		})
	}

	t.Run("the route has no read side", func(t *testing.T) {
		srv, _, _ := newScreenshotServer(t)
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer tok-sess1")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	})
}

func TestInteractionScreenshotRoute_ThroughTheRunnersClient(t *testing.T) {
	srv, c, _ := newScreenshotServer(t)
	own := httpclient.New(srv.URL, "tok-sess1")
	require.NoError(t, own.PutInteractionScreenshot(context.Background(), "ns1", "sess1", "req-1", []byte(screenshotPNG)))
	var renders spiceboxv1alpha1.ArtifactRenderList
	require.NoError(t, c.List(context.Background(), &renders))
	assert.Len(t, renders.Items, 1)

	err := own.PutInteractionScreenshot(context.Background(), "ns1", "sess1", "req-1", []byte(screenshotPNG))
	assert.ErrorContains(t, err, "409", "one screenshot per request")
	other := httpclient.New(srv.URL, "tok-sess2")
	assert.ErrorContains(t, other.PutInteractionScreenshot(context.Background(), "ns1", "sess1", "req-2", []byte(screenshotPNG)), "401")
}
