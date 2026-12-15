package chatgpt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoginValidatesIdentityAndPersistsPrivateRegistration(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, nonce, scope string
		wantError          bool
	}{
		{name: "valid identity and plan permission", scope: directScope},
		{name: "wrong nonce is rejected", nonce: "wrong", scope: directScope, wantError: true},
		{name: "identity only is rejected", scope: "openid email", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var authParams url.Values
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/jwks" {
					require.NoError(t, json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Algorithm: "RS256", Use: "sig"}}}))
					return
				}
				require.NoError(t, r.ParseForm())
				assert.Equal(t, "oaiapp_test", r.Form.Get("client_id"))
				assert.Equal(t, resource, r.Form.Get("resource"))
				assert.NotEmpty(t, r.Form.Get("code_verifier"))
				assert.Equal(t, authParams.Get("redirect_uri"), r.Form.Get("redirect_uri"))
				nonce := authParams.Get("nonce")
				if tc.nonce != "" {
					nonce = tc.nonce
				}
				id, e := jwt.Signed(signer).Claims(jwt.Claims{Issuer: issuer, Subject: "subject-one", Audience: jwt.Audience{"oaiapp_test"}, Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour))}).Claims(map[string]any{"nonce": nonce, "email": "person@example.test"}).Serialize()
				require.NoError(t, e)
				require.NoError(t, json.NewEncoder(w).Encode(tokenResponse{AccessToken: "access-secret", RefreshToken: "refresh-secret", IDToken: id, ExpiresIn: 3600, TokenType: "Bearer", Scope: tc.scope}))
			}))
			defer server.Close()
			c := New(t.TempDir())
			c.tokenURL = server.URL + "/token"
			c.jwksURL = server.URL + "/jwks"
			if !tc.wantError {
				// A registration the user already signed in with and whose
				// plan welcome they dismissed: signing in again must not
				// bring the welcome back.
				seedAccount(t, c, Account{ClientID: "oaiapp_test", Subject: "subject-one", PlanNoticeAcknowledged: true})
			}
			got, err := c.Login(context.Background(), "", func(raw string) error {
				u, e := url.Parse(raw)
				if e != nil {
					return e
				}
				authParams = u.Query()
				assert.Equal(t, "dynamic_agent_client", authParams.Get("client_id"))
				assert.Equal(t, "S256", authParams.Get("code_challenge_method"))
				assert.NotEmpty(t, authParams.Get("ext_agent_host_id"))
				bad, e := http.Get(authParams.Get("redirect_uri") + "?state=wrong&code=ignored")
				if e != nil {
					return e
				}
				assert.Equal(t, 400, bad.StatusCode)
				if e = bad.Body.Close(); e != nil {
					return e
				}
				callback := authParams.Get("redirect_uri") + "?" + url.Values{"state": {authParams.Get("state")}, "code": {"code"}, "client_id": {"oaiapp_test"}}.Encode()
				response, e := http.Get(callback)
				if e != nil {
					return e
				}
				return response.Body.Close()
			})
			if tc.wantError {
				require.Error(t, err)
				accounts, e := c.Store.Accounts(context.Background())
				require.NoError(t, e)
				assert.Empty(t, accounts)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "subject-one", got.Subject)
			saved, e := c.Store.Accounts(context.Background())
			require.NoError(t, e)
			require.Len(t, saved, 1)
			assert.Equal(t, got.ClientID, saved[0].ClientID)
			assert.Equal(t, got.RefreshToken, saved[0].RefreshToken)
			assert.WithinDuration(t, got.ExpiresAt, saved[0].ExpiresAt, time.Millisecond)
			assert.True(t, saved[0].PlanNoticeAcknowledged, "a later sign-in keeps the dismissed plan welcome dismissed")
			info, e := os.Stat(filepath.Join(c.Store.Dir, "accounts.json"))
			require.NoError(t, e)
			assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
		})
	}
}

func TestConcurrentRefreshUsesLatestReplacementAcrossClients(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.NoError(t, r.ParseForm())
		assert.Equal(t, "refresh-old", r.Form.Get("refresh_token"))
		assert.Equal(t, "oaiapp_test", r.Form.Get("client_id"))
		assert.Equal(t, resource, r.Form.Get("resource"))
		assert.Empty(t, r.Form.Get("scope"))
		require.NoError(t, json.NewEncoder(w).Encode(tokenResponse{AccessToken: "access-new", RefreshToken: "refresh-new", TokenType: "Bearer", ExpiresIn: 3600, Scope: directScope}))
	}))
	defer server.Close()
	dir := t.TempDir()
	c := New(dir)
	require.NoError(t, c.Store.transaction(context.Background(), func(st *state) error {
		st.Accounts["oaiapp_test"] = Account{ClientID: "oaiapp_test", Subject: "one", RefreshToken: "refresh-old", ExpiresAt: time.Now().Add(-time.Minute), Scope: directScope}
		return nil
	}))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := New(dir)
			client.tokenURL = server.URL
			a, e := client.Access(context.Background(), "oaiapp_test")
			if e == nil && a.RefreshToken != "refresh-new" {
				e = fmt.Errorf("did not read replacement refresh token")
			}
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	assert.Equal(t, int32(1), calls.Load())
}

func TestTokenErrorsDoNotExposeResponseBodyOrCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "secret-refresh-token", 400) }))
	defer server.Close()
	c := New(t.TempDir())
	c.tokenURL = server.URL
	_, err := c.exchange(context.Background(), url.Values{"refresh_token": {"secret-refresh-token"}})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-refresh-token")
}

func seedAccount(t *testing.T, c *Client, a Account) {
	t.Helper()
	require.NoError(t, c.Store.transaction(context.Background(), func(st *state) error {
		st.Accounts[a.ClientID] = a
		return nil
	}))
}

func storedAccount(t *testing.T, c *Client, id string) Account {
	t.Helper()
	var got Account
	require.NoError(t, c.Store.transaction(context.Background(), func(st *state) error {
		got = st.Accounts[id]
		return nil
	}))
	return got
}

func TestRefreshResponses(t *testing.T) {
	cases := []struct {
		name          string
		handler       http.HandlerFunc
		wantErr       string
		notErr        string
		wantRefresh   string
		wantAccessErr bool
	}{
		{
			name: "refresh omits refresh_token: the current one is kept",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(tokenResponse{AccessToken: "access-new", TokenType: "Bearer", ExpiresIn: 3600}))
			},
			wantRefresh: "refresh-old",
		},
		{
			name: "refresh rotates refresh_token: the replacement is stored",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(tokenResponse{AccessToken: "access-new", RefreshToken: "refresh-new", TokenType: "Bearer", ExpiresIn: 3600}))
			},
			wantRefresh: "refresh-new",
		},
		{
			name:          "503: transient error that does not say sign in again, credential kept",
			handler:       func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) },
			wantErr:       "will retry",
			notErr:        "sign in again",
			wantRefresh:   "refresh-old",
			wantAccessErr: true,
		},
		{
			name:          "429: transient error that does not say sign in again",
			handler:       func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "slow down", http.StatusTooManyRequests) },
			wantErr:       "will retry",
			notErr:        "sign in again",
			wantRefresh:   "refresh-old",
			wantAccessErr: true,
		},
		{
			name: "400 invalid_grant: asks the user to sign in again",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			},
			wantErr:       "sign in again",
			wantRefresh:   "refresh-old",
			wantAccessErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			defer server.Close()
			c := New(t.TempDir())
			c.tokenURL = server.URL
			seedAccount(t, c, Account{ClientID: "oaiapp_test", Subject: "one", RefreshToken: "refresh-old", Scope: directScope, ExpiresAt: time.Now().Add(-time.Minute)})
			got, err := c.Access(context.Background(), "oaiapp_test")
			if tc.wantAccessErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				if tc.notErr != "" {
					assert.NotContains(t, err.Error(), tc.notErr)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, "access-new", got.AccessToken)
			}
			assert.Equal(t, tc.wantRefresh, storedAccount(t, c, "oaiapp_test").RefreshToken)
		})
	}
}

func TestCodeExchangeWithoutRefreshTokenIsIncomplete(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(tokenResponse{AccessToken: "a", TokenType: "Bearer", ExpiresIn: 3600}))
	}))
	defer server.Close()
	c := New(t.TempDir())
	c.tokenURL = server.URL
	_, err := c.exchange(context.Background(), url.Values{"grant_type": {"authorization_code"}})
	assert.ErrorContains(t, err, "incomplete token response")
}

// TestSignOutRevocationDoesNotBlockOtherAccountRefresh pins that sign-out
// releases the cross-process credential lock before its network revocation:
// a slow revocation endpoint must not starve another account's refresh.
func TestSignOutRevocationDoesNotBlockOtherAccountRefresh(t *testing.T) {
	release := make(chan struct{})
	revoking := make(chan struct{})
	var revokedToken atomic.Value
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"revocation_endpoint": srv.URL + "/revoke"}))
		case "/revoke":
			assert.NoError(t, r.ParseForm())
			revokedToken.Store(r.Form.Get("token"))
			close(revoking)
			<-release
		case "/token":
			assert.NoError(t, json.NewEncoder(w).Encode(tokenResponse{AccessToken: "two-new", RefreshToken: "two-refresh-new", TokenType: "Bearer", ExpiresIn: 3600, Scope: directScope}))
		}
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	c := New(t.TempDir())
	c.http = srv.Client()
	c.discoveryURL = srv.URL + "/.well-known/openid-configuration"
	c.revocationHost = u.Host
	c.tokenURL = srv.URL + "/token"
	seedAccount(t, c, Account{ClientID: "one", Subject: "s1", AccessToken: "one-access", RefreshToken: "one-refresh", Scope: directScope, ExpiresAt: time.Now().Add(time.Hour)})
	seedAccount(t, c, Account{ClientID: "two", Subject: "s2", RefreshToken: "two-refresh", Scope: directScope, ExpiresAt: time.Now().Add(-time.Minute)})

	signedOut := make(chan error, 1)
	go func() { signedOut <- c.SignOut(context.Background(), "one") }()
	select {
	case <-revoking:
	case <-time.After(10 * time.Second):
		t.Fatal("revocation never started")
	}

	// Revocation is in flight and blocked: the signed-out account is already
	// cleared locally, and another account still refreshes.
	assert.Empty(t, storedAccount(t, c, "one").RefreshToken, "tokens are cleared before revocation, so no refresh can rotate them back")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	other, err := c.Access(ctx, "two")
	require.NoError(t, err, "another account's refresh must not wait on a sign-out's revocation")
	assert.Equal(t, "two-new", other.AccessToken)

	close(release)
	require.NoError(t, <-signedOut)
	assert.Equal(t, "one-refresh", revokedToken.Load(), "the refresh token captured before clearing is the one revoked")
	_, err = c.Access(context.Background(), "one")
	assert.Error(t, err, "a signed-out account cannot produce an access token")
}

func TestAcknowledgePlanNoticeSurvivesSignOut(t *testing.T) {
	c := New(t.TempDir())
	seedAccount(t, c, Account{ClientID: "oaiapp_test", Subject: "one"})
	assert.False(t, storedAccount(t, c, "oaiapp_test").PlanNoticeAcknowledged)
	require.NoError(t, c.AcknowledgePlanNotice(context.Background(), "oaiapp_test"))
	require.NoError(t, c.SignOut(context.Background(), "oaiapp_test"))
	assert.True(t, storedAccount(t, c, "oaiapp_test").PlanNoticeAcknowledged, "the welcome is per registration, not per sign-in")
	assert.Error(t, c.AcknowledgePlanNotice(context.Background(), "unknown"))
}
