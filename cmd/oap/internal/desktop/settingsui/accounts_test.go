package settingsui

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop/accountui"
)

// TestStart_WithAccounts_RegistersEveryAccountRoute starts the real settings
// server with the account handler attached, the way the menubar app's
// openSettings does. Registering the account routes must not panic against
// the mux's existing "GET /" pattern (a ServeMux conflict panic here killed
// the whole app on the first Settings click), and every route the account
// handler serves must reach it, behind the session cookie.
func TestStart_WithAccounts_RegistersEveryAccountRoute(t *testing.T) {
	var reached []string
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	deps := Deps{}
	var s *Server
	require.NotPanics(t, func() {
		s = startTestServerWith(t, deps, func(s *Server) { s.Accounts = stub })
	}, "Start must not panic when the account routes are registered")
	c := authedClient(t, s)

	for _, route := range accountui.Routes {
		t.Run(route+": reaches the account handler", func(t *testing.T) {
			method, path, ok := strings.Cut(route, " ")
			require.True(t, ok, "account routes are method-qualified")
			reached = nil
			req, err := http.NewRequest(method, "http://"+s.Addr()+path, strings.NewReader("{}"))
			require.NoError(t, err)
			resp, err := c.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusNoContent, resp.StatusCode)
			assert.Equal(t, []string{route}, reached)
		})
	}

	t.Run("account route without the session cookie: refused before the handler", func(t *testing.T) {
		reached = nil
		resp, err := http.Get("http://" + s.Addr() + "/accounts")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.NotEqual(t, http.StatusNoContent, resp.StatusCode)
		assert.Empty(t, reached)
	})
}
