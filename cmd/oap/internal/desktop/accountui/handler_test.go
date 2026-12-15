package accountui_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop/accountui"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/chatgpt"
)

func handlerWithAccount(t *testing.T) *accountui.Handler {
	t.Helper()
	dir := t.TempDir()
	a := chatgpt.Account{ClientID: "oaiapp_one", Subject: "one", Email: "person@example.test", IDToken: "id-token-secret", AccessToken: "access-token-secret", RefreshToken: "refresh-token-secret", Scope: "chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(time.Hour)}
	b, err := json.Marshal(map[string]any{"host_id": "urn:uuid:test", "accounts": map[string]chatgpt.Account{a.ClientID: a}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "accounts.json"), b, 0o600))
	return &accountui.Handler{Client: chatgpt.New(dir)}
}

// TestAccountsListIsRedacted pins that the browser-facing account list carries
// the registration ID, a label and a signed-in flag, and never a token.
func TestAccountsListIsRedacted(t *testing.T) {
	rec := httptest.NewRecorder()
	handlerWithAccount(t).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	body := rec.Body.String()
	for _, secret := range []string{"access-token-secret", "refresh-token-secret", "id-token-secret"} {
		assert.NotContains(t, body, secret)
	}
	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Len(t, got, 1)
	assert.Equal(t, "oaiapp_one", got[0]["id"])
	assert.Equal(t, true, got[0]["signedIn"])
}

func TestAccountsMethodAndRequestChecks(t *testing.T) {
	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{name: "list by POST: 405", method: http.MethodPost, path: "/accounts", want: http.StatusMethodNotAllowed},
		{name: "login by GET: 405", method: http.MethodGet, path: "/accounts/login", want: http.StatusMethodNotAllowed},
		{name: "logout with malformed body: 400", method: http.MethodPost, path: "/accounts/logout", body: "{", want: http.StatusBadRequest},
		{name: "login with no browser opener: 503", method: http.MethodPost, path: "/accounts/login", body: `{"account":""}`, want: http.StatusServiceUnavailable},
		{name: "unknown path: 404", method: http.MethodGet, path: "/accounts/other", want: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handlerWithAccount(t).ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			assert.Equal(t, tc.want, rec.Code)
		})
	}
}
