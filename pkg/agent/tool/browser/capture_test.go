package browser

import (
	"strings"
	"testing"

	"github.com/chromedp/cdproto/network"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func origin(name string, size int) originStorage {
	return originStorage{Origin: name, Local: map[string]string{"k": strings.Repeat("x", size)}}
}

func originNames(b stateBlob) []string {
	var out []string
	for _, o := range b.Origins {
		out = append(out, o.Origin)
	}
	return out
}

// TestMergeBlobOrdersOriginsByLastCapture: the captured origin replaces its prior
// snapshot and moves to the end, so the front of the list is always the least
// recently captured origin — the one boundBlob drops first.
func TestMergeBlobOrdersOriginsByLastCapture(t *testing.T) {
	prior := stateBlob{Origins: []originStorage{origin("https://a.test", 1), origin("https://b.test", 1), origin("https://c.test", 1)}}
	captured := stateBlob{Cookies: []stateCookie{{Name: "sid"}}, Origins: []originStorage{{Origin: "https://a.test", Local: map[string]string{"k": "new"}}}}

	merged := mergeBlob(prior, captured)
	assert.Equal(t, []string{"https://b.test", "https://c.test", "https://a.test"}, originNames(merged))
	assert.Equal(t, "new", merged.Origins[2].Local["k"], "the capture wins for its origin")
	assert.Equal(t, captured.Cookies, merged.Cookies, "the captured jar replaces the prior one")
}

// TestBoundBlob: a blob over the limit drops the least recently captured
// origins until it fits, never the current one; when the current origin alone
// does not fit, nothing is saved and the error says why.
func TestBoundBlob(t *testing.T) {
	const limit = 10_000
	cases := []struct {
		name        string
		blob        stateBlob
		wantOrigins []string
		wantDropped []string
		wantErr     bool
	}{
		{
			name:        "under the limit: saved whole, nothing dropped",
			blob:        stateBlob{Origins: []originStorage{origin("https://a.test", 100), origin("https://b.test", 100)}},
			wantOrigins: []string{"https://a.test", "https://b.test"},
		},
		{
			name:        "over the limit: least recent origins dropped, current kept",
			blob:        stateBlob{Origins: []originStorage{origin("https://a.test", 4000), origin("https://b.test", 4000), origin("https://c.test", 4000)}},
			wantOrigins: []string{"https://b.test", "https://c.test"},
			wantDropped: []string{"https://a.test"},
		},
		{
			name:        "current origin alone over the limit: error, nothing saved",
			blob:        stateBlob{Origins: []originStorage{origin("https://a.test", 100), origin("https://b.test", limit)}},
			wantDropped: []string{"https://a.test"},
			wantErr:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, dropped, err := boundBlob(tc.blob, limit)
			assert.Equal(t, tc.wantDropped, dropped)
			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, data)
				assert.Contains(t, err.Error(), "over the 10000-byte limit")
				return
			}
			require.NoError(t, err)
			assert.LessOrEqual(t, len(data), limit)
			got, err := unmarshalBlob(data)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOrigins, originNames(got))
		})
	}
}

func TestMissingCookies(t *testing.T) {
	saved := []stateCookie{
		{Name: "sid", Domain: "app.example.com", Path: "/", Value: "saved"},
		{Name: "pref", Domain: "app.example.com", Path: "/", Value: "saved"},
		{Name: "sid", Domain: "other.example.com", Path: "/", Value: "saved"},
	}
	live := []*network.Cookie{nil, {Name: "sid", Domain: "app.example.com", Path: "/", Value: "newer"}}

	got := missingCookies(saved, live)
	assert.Equal(t, saved[1:], got, "a cookie the live jar holds (same name, domain, path) is not restored over the newer live one")
	assert.Equal(t, saved, missingCookies(saved, nil), "an empty live jar (a restarted Chrome) gets every saved cookie back")
}

func TestBrowserIDFromDebuggerURL(t *testing.T) {
	cases := []struct {
		name, raw, want string
		wantErr         bool
	}{
		{name: "gate-rewritten browser url: the id", raw: "ws://gate:9222/devtools/browser/0f1e2d3c?t=tok", want: "0f1e2d3c"},
		{name: "page url: error", raw: "ws://gate:9222/devtools/page/0f1e2d3c", wantErr: true},
		{name: "no id: error", raw: "ws://gate:9222/devtools/browser/", wantErr: true},
		{name: "empty: error", raw: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := browserIDFromDebuggerURL(tc.raw)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
