package artifactstore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	blobstore "github.com/authzed/openagentprimitives/pkg/platform/artifactstore/blob"
)

func TestRequireSessionScope(t *testing.T) {
	store := blobstore.NewMem()
	// put stores a byte under key and returns the ref the store minted for it,
	// which is how a real ref is constructed — not a string the test assembles.
	put := func(key string) artifactstore.Ref {
		t.Helper()
		ref, err := store.Put(context.Background(), key, strings.NewReader("x"))
		require.NoError(t, err)
		return ref
	}

	cases := []struct {
		name    string
		store   artifactstore.Store
		ns      string
		session string
		ref     artifactstore.Ref
		wantErr string
	}{
		{name: "own session's artifact: allowed", store: store, ns: "ns1", session: "sess", ref: put("ns1/sess/render/in")},
		{name: "sibling session's artifact: refused", store: store, ns: "ns1", session: "sess", ref: put("ns1/victim/render/in"), wantErr: "belongs to another session"},
		{name: "same session name in another namespace: refused", store: store, ns: "ns1", session: "sess", ref: put("ns2/sess/render/in"), wantErr: "belongs to another session"},
		{name: "session name that is a prefix of another's: refused", store: store, ns: "ns1", session: "sess", ref: put("ns1/sess-other/render/in"), wantErr: "belongs to another session"},
		{name: "ref outside this store's base: refused", store: store, ns: "ns1", session: "sess", ref: "gs://some-other-bucket/ns1/sess/x", wantErr: "does not resolve"},
		{name: "empty session: refused", store: store, ns: "ns1", session: "", ref: put("ns1//x"), wantErr: "incomplete"},
		{name: "nil store: refused", store: nil, ns: "ns1", session: "sess", ref: "mem://ns1/sess/x", wantErr: "no artifact store"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := artifactstore.RequireSessionScope(tc.store, tc.ns, tc.session, tc.ref)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// A runner may name exactly one object: its own upload for this render.
func TestRequireRenderInput(t *testing.T) {
	store := blobstore.NewMem()
	cases := []struct {
		name            string
		store           artifactstore.Store
		ns, sess, rnd   string
		ref             string
		wantErrContains string
	}{
		{name: "the render's own upload: allowed", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://_render-input/ns1/s/ar-1"},
		{name: "another render's upload in the same session: refused", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://_render-input/ns1/s/ar-2", wantErrContains: "not the input uploaded"},
		{name: "another session's upload: refused", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://_render-input/ns1/victim/ar-1", wantErrContains: "not the input uploaded"},
		{name: "another namespace's upload: refused", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://_render-input/ns2/s/ar-1", wantErrContains: "not the input uploaded"},
		{name: "a longer key under the right one: refused", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://_render-input/ns1/s/ar-1/x", wantErrContains: "not the input uploaded"},
		{name: "dot segments are compared raw: refused", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://_render-input/ns1/x/../s/ar-1", wantErrContains: "not the input uploaded"},
		{name: "another artifact of the session: refused", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://ns1/s/tc-uid/stdout", wantErrContains: "not the input uploaded"},
		{name: "foreign store: refused", store: store, ns: "ns1", sess: "s", rnd: "ar-1", ref: "gs://b/_render-input/ns1/s/ar-1", wantErrContains: "does not resolve"},
		{name: "no render name: refused", store: store, ns: "ns1", sess: "s", ref: "mem://_render-input/ns1/s/", wantErrContains: "incomplete"},
		{name: "nil store: refused", ns: "ns1", sess: "s", rnd: "ar-1", ref: "mem://_render-input/ns1/s/ar-1", wantErrContains: "no artifact store"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := artifactstore.RequireRenderInput(tc.store, tc.ns, tc.sess, tc.rnd, artifactstore.Ref(tc.ref))
			if tc.wantErrContains == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErrContains)
		})
	}
}

func TestParseRenderInputKey(t *testing.T) {
	ns, sess, render, ok := artifactstore.ParseRenderInputKey(artifactstore.RenderInputKey("ns1", "s", "ar-1"))
	assert.True(t, ok)
	assert.Equal(t, []string{"ns1", "s", "ar-1"}, []string{ns, sess, render})
	for _, key := range []string{"", "_render-input/", "_render-input/ns1/s", "_render-input/ns1//ar", "_render-input/ns1/s/ar/x", "ns1/s/_render-input/ar"} {
		_, _, _, ok := artifactstore.ParseRenderInputKey(key)
		assert.False(t, ok, "key %q", key)
	}
}
