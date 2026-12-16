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
