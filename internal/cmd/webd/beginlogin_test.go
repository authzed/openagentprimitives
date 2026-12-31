package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/idp/passwordkind"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/passthroughlink"
	"github.com/authzed/openagentprimitives/pkg/web/webui"
	"github.com/authzed/openagentprimitives/pkg/web/webui/registry"
)

const (
	signInTestHost     = "trusted.example"
	signInTestPassword = "correct horse battery staple"
)

// newSignedOutServer builds webd's real route set (registry.All) with its real
// beginLogin and a working password identity provider, for a visitor who never
// has a session cookie.
func newSignedOutServer(t *testing.T) *webui.Server {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	hash, err := passwordkind.HashPassword(signInTestPassword)
	require.NoError(t, err)
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&spiceboxv1alpha1.ClusterIdentityProvider{
			ObjectMeta: metav1.ObjectMeta{Name: spiceboxv1alpha1.ClusterIdentityProviderName, Generation: 1},
			Spec: spiceboxv1alpha1.ClusterIdentityProviderSpec{
				Kind:            "password",
				ClientID:        "admin@ap.local",
				ClientSecretRef: spiceboxv1alpha1.ClusterSecretKeyRef{Namespace: "default", Name: "idp-password", Key: "client_secret"},
				AllowAnyEmail:   true,
			},
			Status: spiceboxv1alpha1.ClusterIdentityProviderStatus{Conditions: []metav1.Condition{{
				Type: spiceboxv1alpha1.ConditionIdPValid, Status: metav1.ConditionTrue, Reason: spiceboxv1alpha1.ReasonIdPReady,
			}}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "idp-password"},
			Data:       map[string][]byte{"client_secret": []byte(hash)},
		},
	).Build()

	signer := passthroughlink.New(make([]byte, 32),
		passthroughlink.WithIssuer(passthroughlink.IssuerIdentityd),
		passthroughlink.WithAudience(passthroughlink.AudienceIdentityd))
	trustedURL := func() string { return "https://" + signInTestHost }
	deps := &artifactViewDeps{webdDeps: &webdDeps{
		k8s: k8s, linkSigner: signer, externalBaseURL: trustedURL, logger: logr.Discard(),
	}}
	s, err := webui.NewServer(
		func(*http.Request) (string, bool) { return "", false },
		newBeginLogin(signer, trustedURL, logr.Discard()),
		func() string { return signInTestHost }, func() string { return "sandbox.example" },
		nil, deps, registry.All())
	require.NoError(t, err)
	return s
}

// TestSignedOutVisit_SignsInAndReturnsToTheExactLink walks a whole sign-in from
// each browser entry page: the page redirects to /oidc/login, the password form
// is submitted, and the browser must land on the link it first opened, query
// string included.
func TestSignedOutVisit_SignsInAndReturnsToTheExactLink(t *testing.T) {
	for _, link := range []string{
		"/session-view/ns1/sess1",
		"/session-view/ns1/sess1?tab=plan&q=a%26b%20c&u=https%3A%2F%2Fevil.example%2F",
		"/sessions?session=ns1%2Fsess1",
		"/artifact-download?artifactId=art-1&sessionRef=ns1%2Fsess1&fn=report.html",
		"/oauth/authorize?response_type=code&client_id=c&redirect_uri=http%3A%2F%2F127.0.0.1%3A1%2Fcb&state=s",
	} {
		t.Run(link, func(t *testing.T) {
			s := newSignedOutServer(t)
			var cookies []*http.Cookie
			do := func(method, target, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, target, strings.NewReader(body))
				r.Host = signInTestHost
				if body != "" {
					r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				}
				for _, c := range cookies {
					r.AddCookie(c)
				}
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, r)
				cookies = append(cookies, rec.Result().Cookies()...)
				return rec
			}

			rec := do(http.MethodGet, link, "")
			require.Equal(t, http.StatusFound, rec.Code, "a signed-out visit must go to sign-in")
			login := rec.Header().Get("Location")
			require.True(t, strings.HasPrefix(login, "https://"+signInTestHost+"/oidc/login?"), "got %q", login)

			rec = do(http.MethodGet, login, "")
			require.Equal(t, http.StatusFound, rec.Code, "sign-in must start; body: %s", rec.Body.String())
			form, err := url.Parse(rec.Header().Get("Location"))
			require.NoError(t, err)
			require.Equal(t, "/password/login", form.Path)

			rec = do(http.MethodPost, "/password/verify",
				url.Values{"state": {form.Query().Get("state")}, "password": {signInTestPassword}}.Encode())
			require.Equal(t, http.StatusFound, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, link, rec.Header().Get("Location"))
		})
	}
}

// TestSignedOutRequest_NonPageRoutesAnswer401 proves the sign-in redirect stays
// on pages: a script, a websocket or a POST cannot follow one, so each must keep
// seeing the 401 it handles.
func TestSignedOutRequest_NonPageRoutesAnswer401(t *testing.T) {
	s := newSignedOutServer(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/session-view/ns1/sess1/live"},
		{http.MethodPost, "/session/ns1/sess1/interact"},
		{http.MethodPost, "/session/ns1/sess1/app-tool-call"},
		{http.MethodGet, "/sessions/api/sessions"},
		{http.MethodGet, "/artifact-view/meta?artifactId=art-1&sessionRef=ns1%2Fsess1"},
		{http.MethodPost, "/oauth/consent"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Host = signInTestHost
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, r)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Empty(t, rec.Header().Get("Location"))
		})
	}
}
