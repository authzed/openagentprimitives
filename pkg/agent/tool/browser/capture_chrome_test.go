package browser

// capture_chrome_test.go exercises the Task C9 persistent-state round trip against
// a REAL Chrome started by the test (startFixture, chrome_test.go): set a cookie
// and a localStorage item on an allowed origin, capture to the StateStore shape,
// clear the browser's state, then prove a fresh Session injects from the store
// and the origin sees both restored. Skipped with a reason when no Chrome binary
// is present (spec §7).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStateStore is an in-memory StateStore: the test analogue of the runner's
// per-session state Secret.
type fakeStateStore struct {
	mu   sync.Mutex
	data []byte
}

func (f *fakeStateStore) Load(context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.data...), nil
}

// failFirstLoadStore is a fakeStateStore whose first Load fails, as a
// transient API error reading the state Secret would.
type failFirstLoadStore struct {
	fakeStateStore
	failed bool
}

func (f *failFirstLoadStore) Load(ctx context.Context) ([]byte, error) {
	f.mu.Lock()
	first := !f.failed
	f.failed = true
	f.mu.Unlock()
	if first {
		return nil, errors.New("state secret unavailable")
	}
	return f.fakeStateStore.Load(ctx)
}

func (f *fakeStateStore) Save(_ context.Context, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data = append([]byte(nil), data...)
	return nil
}

// evalOn runs a JS expression on the session's current page and returns the
// result decoded into out.
func evalOn(t *testing.T, s *Session, expr string, out any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, s.do(ctx, shortTimeout, func(c context.Context) error {
		return runAction(c, func(ac context.Context) error {
			return chromedp.Evaluate(expr, out).Do(ac)
		})
	}))
}

// navSession navigates the session to url.
func navSession(t *testing.T, s *Session, url string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, s.do(ctx, navigateTimeout, func(c context.Context) error {
		return runAction(c, func(ac context.Context) error {
			return chromedp.Navigate(url).Do(ac)
		})
	}))
}

func TestBrowserPersistentStateCaptureInjectRoundTrip(t *testing.T) {
	fx := startFixture(t, siteHandler())
	store := &fakeStateStore{}

	// --- Session A: establish a login (cookie) + localStorage, then capture. ---
	sessA := newSession(fx.gateURL, chromeToken)
	sessA.store = store
	sessA.logName = "roundtrip"
	t.Cleanup(sessA.Close)

	navSession(t, sessA, fx.siteBase+"/")
	var ignore any
	evalOn(t, sessA, `document.cookie = "sid=secret-login-token; path=/"; localStorage.setItem("prefs", "dark"); 0`, &ignore)

	require.NoError(t, sessA.captureAndPersist(context.Background()), "capture after establishing state")

	// The persisted blob carries the cookie and the origin's localStorage.
	var blob stateBlob
	require.NoError(t, json.Unmarshal(store.data, &blob), "state Secret holds valid JSON")
	assert.True(t, hasCookie(blob, "sid", "secret-login-token"), "captured blob carries the session cookie")
	assert.Equal(t, "dark", localValue(blob, "prefs"), "captured blob carries the origin's localStorage")

	// --- Clear everything, as a cold profile would be. ---
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, sessA.do(ctx, shortTimeout, func(c context.Context) error {
		return runAction(c, func(ac context.Context) error {
			if err := storage.ClearCookies().Do(ac); err != nil {
				return err
			}
			var clr any
			return chromedp.Evaluate(`localStorage.clear(); 0`, &clr).Do(ac)
		})
	}))
	navSession(t, sessA, fx.siteBase+"/")
	var clearedCookie, clearedPref string
	evalOn(t, sessA, `document.cookie`, &clearedCookie)
	evalOn(t, sessA, `localStorage.getItem("prefs") || ""`, &clearedPref)
	require.NotContains(t, clearedCookie, "secret-login-token", "cookie must be cleared before inject")
	require.Empty(t, clearedPref, "localStorage must be cleared before inject")

	// --- Session B (fresh connection): inject from the store on first attach,
	// then prove the origin sees the restored cookie + localStorage. ---
	sessB := newSession(fx.gateURL, chromeToken)
	sessB.store = store
	sessB.logName = "roundtrip"
	t.Cleanup(sessB.Close)

	// First navigation triggers maybeInject (cookies browser-wide + DOMStorage per
	// origin) before the page loads.
	navSession(t, sessB, fx.siteBase+"/")

	var gotCookie, gotPref string
	evalOn(t, sessB, `document.cookie`, &gotCookie)
	evalOn(t, sessB, `localStorage.getItem("prefs") || ""`, &gotPref)
	assert.Contains(t, gotCookie, "sid=secret-login-token", "injected cookie must be restored on the origin")
	assert.Equal(t, "dark", gotPref, "injected localStorage must be restored on the origin")
}

// TestBrowserReconnectRestoresLocalStorageSeed: the localStorage seed script is
// registered on the tab, and Close (an interrupt) tears the tab down. A session
// that injected on its first attach, was interrupted before the origin loaded,
// and then reconnected must still restore the origin's saved keys — and must not
// save the empty storage it would otherwise find over them.
func TestBrowserReconnectRestoresLocalStorageSeed(t *testing.T) {
	fx := startFixture(t, siteHandler())
	saved, err := marshalBlob(stateBlob{Origins: []originStorage{{Origin: fx.siteBase, Local: map[string]string{"prefs": "dark"}}}})
	require.NoError(t, err)
	store := &fakeStateStore{data: saved}

	sess := newSession(fx.gateURL, chromeToken)
	sess.store = store
	sess.logName = "reconnect"
	t.Cleanup(sess.Close)

	// First attach injects, on about:blank: the origin has not loaded yet.
	var ignore any
	evalOn(t, sess, `0`, &ignore)
	sess.Close() // an interrupt, before the origin ever loaded

	navSession(t, sess, fx.siteBase+"/")
	var gotPref string
	evalOn(t, sess, `localStorage.getItem("prefs") || ""`, &gotPref)
	assert.Equal(t, "dark", gotPref, "the reconnected tab must restore the origin's saved localStorage")

	require.NoError(t, sess.captureAndPersist(context.Background()))
	var blob stateBlob
	require.NoError(t, json.Unmarshal(store.data, &blob))
	assert.Equal(t, "dark", localValue(blob, "prefs"), "a capture after the reconnect must not overwrite the saved keys")
}

// savedSessionCookie is a persisted blob holding one session cookie (no
// expiry) for the fixture site, the kind a Chrome restart loses.
func savedSessionCookie(t *testing.T) []byte {
	t.Helper()
	data, err := marshalBlob(stateBlob{Cookies: []stateCookie{{Name: "login_session", Value: "saved-login", Domain: "site.test", Path: "/"}}})
	require.NoError(t, err)
	return data
}

func storedBlob(t *testing.T, s StateStore) stateBlob {
	t.Helper()
	data, err := s.Load(context.Background())
	require.NoError(t, err)
	b, err := unmarshalBlob(data)
	require.NoError(t, err)
	return b
}

// TestBrowserRestartRestoresSavedCookies: when the Chrome behind the gate
// restarts, every session cookie is gone from the new browser. The session
// must restore the saved ones into it, so the next capture saves them back
// rather than erasing the stored login with the restarted browser's empty jar.
func TestBrowserRestartRestoresSavedCookies(t *testing.T) {
	fx := startFixture(t, siteHandler())
	store := &fakeStateStore{data: savedSessionCookie(t)}
	sess := newSession(fx.gateURL, chromeToken)
	sess.store = store
	sess.logName = "restart"
	t.Cleanup(sess.Close)

	navSession(t, sess, fx.siteBase+"/")
	require.NoError(t, sess.captureAndPersist(context.Background()))
	require.True(t, hasCookie(storedBlob(t, store), "login_session", "saved-login"), "precondition: the cookie is saved")

	// A Chrome restart: the connection drops, and the next one reaches a new
	// browser instance behind the gate.
	restarted := startFixture(t, siteHandler())
	sess.mu.Lock()
	sess.gateURL = restarted.gateURL
	sess.browseCl()
	sess.mu.Unlock()

	navSession(t, sess, restarted.siteBase+"/")
	var gotCookie string
	evalOn(t, sess, `document.cookie`, &gotCookie)
	assert.Contains(t, gotCookie, "login_session=saved-login", "the restarted browser gets the saved session cookie back")

	require.NoError(t, sess.captureAndPersist(context.Background()))
	assert.True(t, hasCookie(storedBlob(t, store), "login_session", "saved-login"),
		"a capture after the restart must not erase the saved session cookie")
}

// TestBrowserInterruptDoesNotRestoreDeletedCookie: an interrupt (Close) leaves
// the same Chrome running, so its live jar is newer than the saved one. A
// cookie deleted in it (a logout) must not come back from the saved state on
// the reconnect.
func TestBrowserInterruptDoesNotRestoreDeletedCookie(t *testing.T) {
	fx := startFixture(t, siteHandler())
	store := &fakeStateStore{data: savedSessionCookie(t)}
	sess := newSession(fx.gateURL, chromeToken)
	sess.store = store
	sess.logName = "interrupt"
	t.Cleanup(sess.Close)

	navSession(t, sess, fx.siteBase+"/")
	var ignore any
	evalOn(t, sess, `document.cookie = "login_session=; path=/; expires=Thu, 01 Jan 1970 00:00:00 GMT"; 0`, &ignore)
	sess.Close()

	navSession(t, sess, fx.siteBase+"/")
	var gotCookie string
	evalOn(t, sess, `document.cookie`, &gotCookie)
	assert.NotContains(t, gotCookie, "login_session", "a reconnect to the same browser must not restore a cookie deleted in it")
}

// TestBrowserFailedLoadDoesNotEraseSavedCookies: a Load that fails on the
// first call leaves the browser without the saved cookies. They must be
// restored once a later Load succeeds, and a capture must never save the
// unrestored jar over them.
func TestBrowserFailedLoadDoesNotEraseSavedCookies(t *testing.T) {
	fx := startFixture(t, siteHandler())
	store := &failFirstLoadStore{fakeStateStore: fakeStateStore{data: savedSessionCookie(t)}}
	sess := newSession(fx.gateURL, chromeToken)
	sess.store = store
	sess.logName = "failed-load"
	t.Cleanup(sess.Close)

	navSession(t, sess, fx.siteBase+"/") // the first Load fails here
	require.True(t, store.failed, "precondition: the first Load failed")

	require.NoError(t, sess.captureAndPersist(context.Background()))
	assert.True(t, hasCookie(storedBlob(t, store), "login_session", "saved-login"),
		"a capture after a failed Load must keep the saved session cookie")
	var gotCookie string
	evalOn(t, sess, `document.cookie`, &gotCookie)
	assert.Contains(t, gotCookie, "login_session=saved-login", "the saved cookie is restored once a Load succeeds")
}

// dropDuringFirstLoadStore is a fakeStateStore whose first Load drops the
// session's browser connection before returning the saved state, as a gate
// websocket closing in the middle of the restore would. The restore that
// follows fails against the cancelled connection.
type dropDuringFirstLoadStore struct {
	fakeStateStore
	sess    *Session
	dropped bool
}

func (f *dropDuringFirstLoadStore) Load(ctx context.Context) ([]byte, error) {
	f.mu.Lock()
	first := !f.dropped
	f.dropped = true
	f.mu.Unlock()
	if first && f.sess.browseCl != nil {
		f.sess.browseCl() // Load runs under the session lock, inside maybeInject
	}
	return f.fakeStateStore.Load(ctx)
}

// TestBrowserFailedRestoreDoesNotEraseSavedCookies pins that a cookie restore
// which fails after the saved state loaded is not recorded as done: the
// reconnect reaches the SAME Chrome (so its id is unchanged), restores the
// cookies again, and the next capture keeps the stored login.
func TestBrowserFailedRestoreDoesNotEraseSavedCookies(t *testing.T) {
	fx := startFixture(t, siteHandler())
	sess := newSession(fx.gateURL, chromeToken)
	store := &dropDuringFirstLoadStore{fakeStateStore: fakeStateStore{data: savedSessionCookie(t)}, sess: sess}
	sess.store = store
	sess.logName = "failed-restore"
	t.Cleanup(sess.Close)

	// The first call's restore fails: the connection drops during Load.
	require.NoError(t, sess.do(context.Background(), shortTimeout, func(context.Context) error { return nil }))
	require.True(t, store.dropped, "precondition: the connection dropped during the first Load")

	navSession(t, sess, fx.siteBase+"/") // reconnects to the same Chrome
	require.NoError(t, sess.captureAndPersist(context.Background()))
	assert.True(t, hasCookie(storedBlob(t, store), "login_session", "saved-login"),
		"a capture after a failed restore must keep the saved session cookie")
	var gotCookie string
	evalOn(t, sess, `document.cookie`, &gotCookie)
	assert.Contains(t, gotCookie, "login_session=saved-login", "the restore is retried on the reconnect")
}

// TestBrowserEphemeralCapturesNothing proves a nil store (ephemeral toolbox)
// never writes anything, even after an explicit capture call.
func TestBrowserEphemeralCapturesNothing(t *testing.T) {
	fx := startFixture(t, siteHandler())
	sess := newSession(fx.gateURL, chromeToken) // no store => ephemeral
	t.Cleanup(sess.Close)
	navSession(t, sess, fx.siteBase+"/")
	var ignore any
	evalOn(t, sess, `document.cookie = "sid=x; path=/"; 0`, &ignore)
	// captureAndPersist is a no-op with a nil store: it returns nil and touches
	// nothing (there is nowhere to write).
	require.NoError(t, sess.captureAndPersist(context.Background()))
}

func siteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><body><h1>Login</h1></body></html>`))
	})
}

func hasCookie(b stateBlob, name, value string) bool {
	for _, c := range b.Cookies {
		if c.Name == name && c.Value == value {
			return true
		}
	}
	return false
}

func localValue(b stateBlob, key string) string {
	for _, o := range b.Origins {
		if v, ok := o.Local[key]; ok {
			return v
		}
	}
	return ""
}
