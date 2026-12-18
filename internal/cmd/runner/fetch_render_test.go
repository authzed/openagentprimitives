package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
)

// Content the operator accepted must load whole, and anything larger must be an
// error: a page cut off part way still displays, with nothing to say it is
// incomplete.
func TestFetchRenderBytes_SizeLimit(t *testing.T) {
	cases := []struct {
		name    string
		size    int64
		wantErr error
	}{
		{name: "widget limit: whole", size: channelassets.MaxWidgetBytes},
		{name: "exactly the artifact limit: whole", size: channelassets.MaxArtifactBytes},
		{name: "one byte over: ErrTooLarge and no content", size: channelassets.MaxArtifactBytes + 1, wantErr: channelassets.ErrTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write(bytes.Repeat([]byte("x"), int(tc.size)))
			}))
			t.Cleanup(srv.Close)
			got, mime, err := fetchRenderBytes(context.Background(), srv.URL, "tok", "ns", "sess", "ar-1")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Len(t, got, int(tc.size))
			assert.Equal(t, "text/html", mime)
		})
	}
}
