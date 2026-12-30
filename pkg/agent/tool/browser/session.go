// Package browser synthesizes the runner-side observation tools for one
// resolved BrowserToolbox. The tools drive a per-session Chrome over chromedp,
// reaching it ONLY through the browser gate (pkg/tools/browsergate): the
// DevTools control plane is reached over the gate's authenticated reverse
// proxy, and Chrome's own egress is policy-enforced by the gate's forward
// proxy. The tools additionally pre-check every navigation host against the
// toolbox's browserpolicy BEFORE handing a URL to Chrome, so an out-of-policy
// host is refused without a round-trip.
//
// All tools of one toolbox share a single Session (one Chrome connection) and a
// single Origin, so toolguard's origin-level circuit breaker treats them as one
// upstream — mirroring pkg/agent/tool/sidecartoolbox's origin wrapper.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/authzed/openagentprimitives/pkg/platform/identity/directcred"
	"github.com/authzed/openagentprimitives/pkg/tools/browserpolicy"
)

// connectRetryDelay is the pause before the single reconnect attempt. The pod
// is Ready before the first tool call, but a lazy connect with one retry makes
// a wake race harmless.
const connectRetryDelay = 500 * time.Millisecond

// credHoldTTL bounds how long a Fetched website credential lingers in the
// in-memory hold (spec §5.3). A login flow (type username, type password,
// type OTP, submit) completes in seconds; a few minutes covers a slow page
// without keeping the plaintext around for the session's lifetime. The hold is
// ALSO dropped on Close, so this is only the upper bound for an idle session.
const credHoldTTL = 3 * time.Minute

// Session owns the lazily-established chromedp connection to one per-session
// browser, reached through the gate. It is shared by every tool of a toolbox
// and is safe for concurrent use: all browser operations serialize under mu, so
// a single Chrome tab is never driven by two calls at once and the per-snapshot
// ref map is always rebuilt atomically.
type Session struct {
	gateURL string
	token   string

	// review records the acting calls reviewed before they run (review.go).
	review reviewState

	// authorizedHosts records, per call (op + arguments), the hosts NamedArgs
	// read when those calls were authorized, most recent last. A call with no
	// element tying it to a page (press, a human's code) takes the most recent
	// one when it lands. Guarded by pressMu.
	pressMu         sync.Mutex
	authorizedHosts map[string][]string

	// newAllocator creates the chromedp allocator for parent. Overridable only
	// for tests; production always dials the gate's /json/version with the token.
	newAllocator func(parent context.Context) (context.Context, context.CancelFunc)

	// currentHost reads the canonical host of the live page. Overridable for
	// tests (production reads chromedp.Location through the gate and
	// canonicalizes it); newSession wires the live implementation. It backs
	// CurrentHost, which the acting tools' web_host authorization check reads as
	// the per-call resource instance.
	currentHost func() string

	mu        sync.Mutex
	rootCtx   context.Context
	rootStop  context.CancelFunc
	allocStop context.CancelFunc
	browseCtx context.Context
	browseCl  context.CancelFunc
	connected bool

	// refs is the latest snapshot's ref map, rebuilt atomically by read/find.
	// A ref not present here is stale (the page changed since it was minted).
	refs map[string]refEntry
	// numbering gives a DOM node the same ref across snapshots of one page, so
	// a ref never moves to a different element when the page changes. It is
	// reset on navigation along with refs.
	numbering refNumbering

	// pageLost means no page the agent opened is in the tab: it starts true (a
	// new Session, built by a fresh runner process or for a recreated browser
	// pod, has only a blank tab, while the agent may still hold the old page in
	// its transcript) and is set again when a live connection is torn down (a
	// Chrome or gate restart, Cancel, Close). Every page operation but navigate
	// refuses until a navigate succeeds, instead of reading an empty page as if
	// it were the one the agent had open.
	pageLost bool

	// docLoader is the main frame's loader ID when the current refs were
	// minted, or "" when no ref has been minted since the last clearRefs. A page
	// that navigates itself (a script redirect, a meta refresh) loads a new
	// document without any tool clearing the refs, and backend node IDs are
	// unique only within one renderer, so a cross-site document can reuse the
	// old page's IDs. run compares the live loader with this before every page
	// operation and drops the refs when it changed.
	docLoader cdp.LoaderID
	// refGen counts clearRefs calls, so an operation that resolves a ref and
	// then releases mu (wait_for's polling) can tell the refs were reset since.
	refGen uint64

	// netMu guards the network-event capture below. It is SEPARATE from mu
	// because the chromedp event listener fires on its own goroutine while mu is
	// held for the in-flight do(); sharing mu would deadlock.
	netMu      sync.Mutex
	reqURLs    map[network.RequestID]string // per-navigation request URLs
	blockedURL string                       // the last URL a gate/proxy denial failed on

	// credMu guards the credential hold and the blanked-field set below. It is
	// SEPARATE from mu: the filler reads/writes the hold OUTSIDE do() (the Fetch
	// is network I/O that must not hold the single browser lock), so sharing mu
	// would serialize a vault round-trip against every browser op. Close acquires
	// mu then credMu; nothing acquires them in the other order, so there is no
	// deadlock.
	credMu sync.Mutex
	// hold is the short-lived, time-bounded cache of Fetched website credentials
	// (spec §5.3), keyed by canonical host. A value here is for IMMEDIATE USE
	// ONLY — never logged, never persisted, dropped on expiry and on Close.
	hold map[string]heldCred
	// blanked is the set of DOM backend node IDs a credential was typed into,
	// recorded by the type tool for Phase C Task C5's blanking pass to consume.
	blanked map[int64]bool
	// filledByDoc records, per document (the main frame's loader ID when the
	// field was filled), the backend node IDs a secret was typed into. It is
	// what an approval screenshot paints over, and unlike blanked it is NOT
	// cleared on navigate/follow/back: a fragment or history navigation keeps
	// the same document on screen, and a back-forward cache restore brings an
	// old one back intact, so "the agent navigated" does not mean "the typed
	// value is gone". A capture paints the fields recorded for the document
	// currently loaded, so a document that really is gone contributes nothing.
	// Cleared only when the connection is torn down.
	filledByDoc map[cdp.LoaderID]map[int64]bool
	// agentTyped maps each node the agent typed plain text into to the exact
	// text it typed, so a snapshot shows a field's value only while it is still
	// that text (see snapValues).
	agentTyped map[int64]string

	// store persists captured session state (cookies + localStorage) across reap
	// and wake for a `persistent` toolbox (Task C9). nil for an `ephemeral`
	// toolbox, which disables capture and inject entirely. Written by the runner's
	// per-session state Secret, the sole writer of that Secret's content.
	store StateStore
	// logName is the LLM-facing toolbox name, used only as structured log context
	// for best-effort capture/inject failures.
	logName string
	// browserID names the Chrome instance the current connection reached: the
	// id in its /devtools/browser/<id> debugger URL, which changes on every
	// Chrome launch. Empty until read (cleared when the connection is torn
	// down), and left empty when the read fails, so it is retried.
	browserID string
	// cookiesRestoredTo is the browserID the saved cookies were last restored
	// into. The cookie jar is browser-wide and outlives a connection, so a
	// reconnect to the SAME Chrome (an interrupt) restores nothing: the live
	// jar is newer, and restoring could undo a logout. A different browserID
	// means Chrome restarted, and a restart loses every session cookie, so the
	// saved ones are restored again. It is set only once the saved cookies
	// were actually restored (or there were none to restore), and
	// captureAndPersist refuses to save until it matches the current
	// browserID, so a jar that was never restored — including one whose
	// restore failed partway — is never saved over the stored one. A failed
	// restore is retried on the next call; only missing cookies are set, so a
	// retry never undoes what the live jar already holds.
	cookiesRestoredTo string
	// seedRegistered records that the localStorage seed script is registered
	// on the current target. The script is per TARGET: this is cleared whenever
	// the target is torn down (Close), so the next connection registers it
	// again. Like the fields above it is guarded by mu (set inside do(), which
	// holds mu), so a concurrent first tool call injects exactly once. It is set
	// only when registering succeeded (or there was nothing to seed); until
	// then each call retries, and captureAndPersist saves no localStorage, so
	// the saved keys of an origin are kept rather than replaced by a page that
	// never got them back.
	seedRegistered bool
}

// heldCred is one Fetched credential kept briefly in the §5.3 hold so repeated
// placeholders for a host (username, password, otp, …) resolve from a single
// Fetch. Carries an expiry so a stale entry is never reused.
type heldCred struct {
	cred      directcred.Credential
	expiresAt time.Time
}

// refEntry is what a per-snapshot "e<N>" ref resolves to: the DOM backend node
// and the rendered role, so follow can both locate the element and refuse a
// non-link without a second round-trip.
type refEntry struct {
	backendNodeID int64
	role          string
}

// newSession builds a Session for a gate URL + per-session token. gateURL is
// "http://<BrowserPodIP>:<GatePort>"; the connection is not made until the
// first tool call.
func newSession(gateURL, token string) *Session {
	s := &Session{
		gateURL:   gateURL,
		token:     token,
		refs:      map[string]refEntry{},
		numbering: newRefNumbering(),
		hold:      map[string]heldCred{},
		blanked:   map[int64]bool{},
		pageLost:  true,
	}
	s.newAllocator = func(parent context.Context) (context.Context, context.CancelFunc) {
		// The gate rewrites /json/version's webSocketDebuggerUrl back to itself
		// WITH the token, so chromedp stays on the authenticated gate rather than
		// dialing Chrome directly. chromedp's default modifyURL preserves the
		// query, so the token reaches the gate's auth check.
		return chromedp.NewRemoteAllocator(parent, s.gateURL+"/json/version?t="+s.token)
	}
	s.currentHost = s.liveCurrentHost
	return s
}

// CurrentHost returns the canonical host (browserpolicy.CanonicalHost) of the
// current page, or "" when there is no live page (about:blank), the location
// cannot be read, or the host fails canonicalization.
//
// Empty is the fail-closed answer by design: an acting tool exposes this as the
// web_host resource instance its External check resolves against, and an empty
// id resolves to an UnresolvedResource denial — routed to a human, never a
// silent allow.
func (s *Session) CurrentHost() string { return s.currentHost() }

// liveCurrentHost reads chromedp.Location through the gate and canonicalizes its
// host. Every failure collapses to "" (fail-closed); nothing is surfaced to the
// caller, because an acting call with no resolvable host must deny, not error.
func (s *Session) liveCurrentHost() string {
	var loc string
	if err := s.do(context.Background(), shortTimeout, func(c context.Context) error {
		return runAction(c, func(ac context.Context) error { return chromedp.Location(&loc).Do(ac) })
	}); err != nil {
		return ""
	}
	u, err := url.Parse(loc)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host, err := browserpolicy.CanonicalHost(u.Hostname())
	if err != nil {
		return ""
	}
	return host
}

// ensureConnected establishes the chromedp connection on first use, with one
// retry. It must be called with s.mu held. Every failure is returned with
// context; nothing is swallowed.
func (s *Session) ensureConnected() error {
	if s.connected && s.browseCtx != nil && s.browseCtx.Err() == nil {
		return nil
	}
	if s.connected {
		// The connection was lost underneath us: chromedp cancels the browser
		// context when the websocket to the gate drops (a Chrome or gate
		// container restart keeps the pod IP, so nothing re-synthesizes these
		// tools). Drop the dead handles and reconnect rather than failing every
		// later call with "context canceled".
		s.teardownLocked()
	}
	if s.rootCtx == nil {
		// Parent on a session-scoped context, NOT a single call's context: the
		// browser connection outlives any one Execute. Close tears it down.
		s.rootCtx, s.rootStop = context.WithCancel(context.Background())
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		allocCtx, allocStop := s.newAllocator(s.rootCtx)
		browseCtx, browseCl := chromedp.NewContext(allocCtx)
		// Boot on browseCtx itself: a derived, immediately-cancelled context
		// would tear down the target chromedp just created. chromedp's own dial
		// and modifyURL timeouts bound this; the pod is Ready before first use.
		// Enabling Network lets the listener name the host a redirect was denied
		// at, rather than the chrome-error pseudo-host Location reports.
		if err := chromedp.Run(browseCtx, network.Enable()); err == nil {
			s.allocStop = allocStop
			s.browseCtx = browseCtx
			s.browseCl = browseCl
			s.connected = true
			s.reqURLs = map[network.RequestID]string{}
			chromedp.ListenTarget(browseCtx, s.onNetworkEvent)
			return nil
		} else {
			browseCl()
			allocStop()
			lastErr = err
		}
		if attempt == 0 {
			time.Sleep(connectRetryDelay)
		}
	}
	// The allocator URL carries the gate token as ?t=, and url.Error (and a
	// websocket dial error on the rewritten debugger URL) quotes it. This error
	// reaches the tool result, so the token is redacted and the original error
	// is deliberately NOT wrapped: nothing up the chain can print it.
	return errors.New(s.redact("connecting to browser gate " + s.gateURL + ": " + lastErr.Error()))
}

// redact replaces the gate token in msg.
func (s *Session) redact(msg string) string {
	if s.token == "" {
		return msg
	}
	return strings.ReplaceAll(msg, s.token, "REDACTED")
}

// redactQuery is redact for a message that may quote the token query-escaped,
// as a URL built with url.QueryEscape does.
func (s *Session) redactQuery(msg string) string {
	if s.token == "" {
		return msg
	}
	return strings.ReplaceAll(s.redact(msg), url.QueryEscape(s.token), "REDACTED")
}

// errPageLost is what a page operation returns when no page the agent opened
// is in the tab: none has been opened by this browser session yet, or the
// connection was reset and the reconnect opened a fresh blank tab. Either way
// the refs and page the agent may remember do not exist here.
var errPageLost = errors.New("no page is open in the browser (none has been opened yet, or the browser session was reset); call navigate first")

// do runs fn against the browser tab, honoring the caller's ctx for
// cancellation and applying a per-call timeout. It serializes all browser
// operations and connects lazily. fn receives a context already bound to the
// chromedp browser context, so it can invoke chromedp.Run / cdproto actions.
func (s *Session) do(ctx context.Context, timeout time.Duration, fn func(ctx context.Context) error) error {
	return s.run(ctx, timeout, false, fn)
}

// doPage is do for an operation on the page the agent already has open: the
// observations (read, find, follow, scroll, back, wait_for, screenshot) and the
// actions (type, the human-step code entry, click, press, select, submit). It
// refuses with errPageLost until a navigate has succeeded on this connection,
// so an action never lands on the fresh blank tab. The check runs after
// ensureConnected because that is where a lost connection is found. It also
// drops the refs when the page loaded a new document by itself since they were
// minted (see docLoader), so a ref never resolves on a document it was not
// read from.
func (s *Session) doPage(ctx context.Context, timeout time.Duration, fn func(ctx context.Context) error) error {
	return s.run(ctx, timeout, true, fn)
}

func (s *Session) run(ctx context.Context, timeout time.Duration, needPage bool, fn func(ctx context.Context) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureConnected(); err != nil {
		return err
	}
	// Inject persisted state on the FIRST attach after a pod boot, before fn runs —
	// so a wake's restored cookies are in place before the first browser action.
	// Once per boot, best-effort, under mu (the connection is live here). A nil
	// store (ephemeral) or an empty Secret (first boot) makes this a no-op.
	s.maybeInject(ctx)
	if needPage && s.pageLost {
		return errPageLost
	}
	runCtx, cancel := context.WithTimeout(s.browseCtx, timeout)
	defer cancel()
	// Propagate the caller's cancellation (an interrupt or the LLM call ending)
	// into the chromedp run, which is parented on the long-lived browser ctx.
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	if needPage {
		if err := s.syncDocumentLocked(runCtx); err != nil {
			return err
		}
	}
	// A reviewed acting call re-checks, inside this same critical section and
	// before acting, that the page still shows what was reviewed (review.go).
	if check := actionCheckFrom(ctx); check != nil {
		if err := check(runCtx); err != nil {
			return err
		}
	}
	return fn(runCtx)
}

// maybeInject restores persisted state into the connection. It is called with
// s.mu held (from do, right after ensureConnected) and runs directly on
// s.browseCtx — NOT through s.do, which would re-lock mu. The cookie jar is
// browser-wide, so the saved cookies are restored once per Chrome INSTANCE
// (see cookiesRestoredTo), and only those the live jar does not already hold;
// the localStorage seed script belongs to the target and is registered once
// per connection (Close clears seedRegistered). A nil store disables it; an
// empty blob (first boot) injects nothing. Failures are LOGGED with context and
// swallowed (repo rule: never crash the turn on a best-effort restore — the
// login simply isn't present and the model re-logs-in, spec §5.5).
func (s *Session) maybeInject(ctx context.Context) {
	if s.store == nil {
		return
	}
	if s.browserID == "" {
		id, err := s.readBrowserID(ctx)
		if err != nil {
			// Without the instance id a restart cannot be told from an interrupt,
			// so cookies are neither restored nor (captureAndPersist) saved until
			// a later call reads it.
			slog.Warn("browser: could not identify the browser instance; saved cookies are not restored or saved until it can be",
				"toolbox", s.logName, "gate", s.gateURL, "err", err.Error())
		} else {
			s.browserID = id
		}
	}
	cookies := s.browserID != "" && s.cookiesRestoredTo != s.browserID
	seed := !s.seedRegistered
	if !cookies && !seed {
		return
	}
	data, err := s.store.Load(ctx)
	if err != nil {
		// Nothing is marked: the next call loads again, and until it succeeds
		// captureAndPersist will not save the unrestored jar over the stored one.
		slog.Warn("browser: load persisted state failed; will retry on the next call",
			"toolbox", s.logName, "gate", s.gateURL, "err", err.Error())
		return
	}
	// markDone records a step that needs no retry: it succeeded, or there is
	// nothing it could ever restore from this blob.
	markDone := func(cookiesDone, seedDone bool) {
		if cookies && cookiesDone {
			s.cookiesRestoredTo = s.browserID
		}
		if seed && seedDone {
			s.seedRegistered = true
		}
	}
	blob, err := unmarshalBlob(data)
	if err != nil {
		// Retrying cannot fix the stored bytes, so both steps are marked done
		// and the next capture replaces the unreadable blob.
		slog.Warn("browser: persisted state is unreadable; starting with a clean session",
			"toolbox", s.logName, "gate", s.gateURL, "err", err.Error())
		markDone(true, true)
		return
	}
	if cookies {
		// Each step gets its own deadline, so a slow cookie restore cannot also
		// time out the seed registration.
		if err := restoreCookiesBounded(s.browseCtx, blob); err != nil {
			slog.Warn("browser: inject persisted cookies failed; will retry on the next call, and the stored login is not saved over until it succeeds",
				"toolbox", s.logName, "gate", s.gateURL, "browser", s.browserID, "err", err.Error())
		} else {
			markDone(true, false)
		}
	}
	if seed {
		if err := registerSeedBounded(s.browseCtx, blob); err != nil {
			slog.Warn("browser: restore persisted localStorage failed; will retry on the next call, and saved localStorage is not replaced until it succeeds",
				"toolbox", s.logName, "gate", s.gateURL, "err", err.Error())
		} else {
			markDone(false, true)
		}
	}
}

// restoreCookiesBounded restores the blob's missing cookies under its own
// shortTimeout. An empty jar restores nothing and succeeds.
func restoreCookiesBounded(parent context.Context, blob stateBlob) error {
	if len(blob.Cookies) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, shortTimeout)
	defer cancel()
	return restoreMissingCookies(ctx, blob)
}

// registerSeedBounded registers the blob's localStorage seed under its own
// shortTimeout. A blob with no origins has nothing to seed and succeeds.
func registerSeedBounded(parent context.Context, blob stateBlob) error {
	if len(blob.Origins) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, shortTimeout)
	defer cancel()
	return registerLocalStorageSeed(ctx, blob)
}

// errStateNotRestored refuses a capture while the saved state has not been
// restored into the Chrome the connection reached, so a restarted browser's
// empty jar is never saved over the stored login.
var errStateNotRestored = errors.New("saved browser state is not yet restored into this browser instance; keeping the stored state rather than saving over it")

// browserIDPrefix is the path of a browser-level DevTools websocket; the rest
// of the path is the id Chrome mints at launch.
const browserIDPrefix = "/devtools/browser/"

// readBrowserID asks the gate which Chrome instance it fronts: the path of the
// webSocketDebuggerUrl in its /json/version answer, which Chrome mints anew on
// every launch and the gate passes through.
func (s *Session) readBrowserID(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, shortTimeout)
	defer cancel()
	// The request URL carries the gate token as ?t=, and a url.Error quotes
	// the URL, so both errors are redacted and deliberately NOT wrapped (as in
	// ensureConnected): the caller logs this error.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.gateURL+"/json/version?t="+url.QueryEscape(s.token), nil)
	if err != nil {
		return "", errors.New(s.redactQuery("build browser version request: " + err.Error()))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", errors.New(s.redactQuery("read browser version: " + err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("read browser version: gate answered %s", resp.Status)
	}
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", fmt.Errorf("decode browser version: %w", err)
	}
	return browserIDFromDebuggerURL(v.WebSocketDebuggerURL)
}

// browserIDFromDebuggerURL extracts the instance id from a browser-level
// DevTools websocket URL (ws://host/devtools/browser/<id>?t=…).
func browserIDFromDebuggerURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse browser debugger url: %w", err)
	}
	id, ok := strings.CutPrefix(u.Path, browserIDPrefix)
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", fmt.Errorf("browser debugger url %q has no browser id", u.Path)
	}
	return id, nil
}

// captureAndPersist captures the live cookie jar + current-origin localStorage,
// merges it with the prior saved blob, and writes it back through the StateStore.
// A no-op for an ephemeral toolbox (nil store). Every failure is RETURNED with
// context so the caller can log and continue (capture must never fail a turn —
// the next acting call or the SIGTERM capture retries). Not called with mu held:
// the capture goes through s.do (which takes mu) and the store I/O runs outside it.
func (s *Session) captureAndPersist(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	var captured stateBlob
	if err := s.do(ctx, shortTimeout, func(c context.Context) error {
		// do ran maybeInject first. If the saved cookies are still not restored
		// into this Chrome (its id could not be read, or the saved state could
		// not be loaded), the live jar may be a restarted browser's empty one:
		// saving it would erase the stored login. Keep the stored state.
		if s.browserID == "" || s.cookiesRestoredTo != s.browserID {
			return errStateNotRestored
		}
		if err := captureInto(c, &captured); err != nil {
			return err
		}
		if !s.seedRegistered {
			// The page never got the saved localStorage back, so its storage
			// is not a newer version of the saved keys: leave Origins empty
			// and mergeBlob keeps every saved origin as it was.
			captured.Origins = nil
		}
		return nil
	}); err != nil {
		return fmt.Errorf("capture browser state: %w", err)
	}
	prior, err := s.store.Load(ctx)
	if err != nil {
		return fmt.Errorf("load prior browser state: %w", err)
	}
	priorBlob, err := unmarshalBlob(prior)
	if err != nil {
		// A corrupt prior blob must not block a fresh capture: start from the
		// capture alone rather than refusing to persist anything.
		slog.Warn("browser: prior persisted state is unreadable; overwriting with a fresh capture",
			"toolbox", s.logName, "err", err.Error())
		priorBlob = stateBlob{}
	}
	data, dropped, err := boundBlob(mergeBlob(priorBlob, captured), maxStateBlobBytes)
	if err != nil {
		return fmt.Errorf("bound browser state for toolbox %s: %w", s.logName, err)
	}
	if len(dropped) > 0 {
		slog.Info("browser: persisted state is over its size limit; dropped the least recently captured sites' localStorage",
			"toolbox", s.logName, "dropped", dropped, "limit", maxStateBlobBytes)
	}
	if err := s.store.Save(ctx, data); err != nil {
		return fmt.Errorf("persist browser state: %w", err)
	}
	return nil
}

// onNetworkEvent records request URLs and, on a gate/proxy-denied load failure,
// the URL it failed at — so navigate can name the real blocked host (e.g. a
// redirect target) instead of Chrome's chrome-error pseudo-host. Runs on
// chromedp's event goroutine; guarded by netMu, never mu.
func (s *Session) onNetworkEvent(ev any) {
	switch e := ev.(type) {
	case *network.EventRequestWillBeSent:
		if e.Request == nil {
			return
		}
		s.netMu.Lock()
		if len(s.reqURLs) < 1024 { // bounded; reset per navigation keeps it small
			s.reqURLs[e.RequestID] = e.Request.URL
		}
		s.netMu.Unlock()
	case *network.EventLoadingFailed:
		if !isProxyDenial(e.ErrorText) && e.BlockedReason == "" {
			return
		}
		s.netMu.Lock()
		if u, ok := s.reqURLs[e.RequestID]; ok {
			s.blockedURL = u
		}
		s.netMu.Unlock()
	}
}

// resetBlocked clears the per-navigation capture before a navigation starts.
func (s *Session) resetBlocked() {
	s.netMu.Lock()
	s.blockedURL = ""
	s.reqURLs = map[network.RequestID]string{}
	s.netMu.Unlock()
}

// blockedHost returns the host of the last gate/proxy-denied URL, waiting
// briefly for the async LoadingFailed event to arrive, or "" if none.
func (s *Session) blockedHost() string {
	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		s.netMu.Lock()
		u := s.blockedURL
		s.netMu.Unlock()
		if u != "" {
			return hostOf(u)
		}
		if time.Now().After(deadline) {
			return ""
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// setRefs atomically replaces the latest snapshot's ref map.
func (s *Session) setRefs(refs map[string]refEntry) {
	s.refs = refs
}

// syncDocumentLocked drops the refs when the main frame now shows a different
// document from the one they were minted on, and records the live document as
// the one the refs (about to be) minted belong to. A same-document change (a
// fragment, pushState) keeps the loader, and so the refs. Must be called with
// s.mu held, with a context bound to the browser.
func (s *Session) syncDocumentLocked(c context.Context) error {
	loader, err := mainFrameLoaderID(c)
	if err != nil {
		return err
	}
	if s.docLoader != "" && s.docLoader != loader {
		s.clearRefs()
	}
	s.docLoader = loader
	return nil
}

// clearRefs drops the ref map; any ref presented afterward is stale. Called on
// every navigation (navigate / successful follow / back), and by run when the
// page loaded a new document by itself, because the page the refs described is
// gone. The node table and the recorded document are reset too, but the ref
// counter is not: a ref minted on the old page is never handed out again, so it
// reports stale rather than resolving to an element on the new page.
func (s *Session) clearRefs() {
	s.refs = map[string]refEntry{}
	s.numbering.reset()
	s.docLoader = ""
	s.refGen++
}

// pageLoaded records a successful navigation: the agent has a real page open
// again, so page operations are allowed.
func (s *Session) pageLoaded() {
	s.pageLost = false
}

// lookupRef returns the entry for ref, and whether it is present (i.e. not
// stale). Must be called with s.mu held (callers already hold it inside do).
func (s *Session) lookupRef(ref string) (refEntry, bool) {
	e, ok := s.refs[ref]
	return e, ok
}

// heldCredential returns the hold's entry for host, and whether it is present
// and unexpired. An expired entry is dropped and reported absent. Safe for
// concurrent use; takes credMu, never mu.
func (s *Session) heldCredential(host string) (directcred.Credential, bool) {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	hc, ok := s.hold[host]
	if !ok {
		return directcred.Credential{}, false
	}
	if time.Now().After(hc.expiresAt) {
		delete(s.hold, host)
		return directcred.Credential{}, false
	}
	return hc.cred, true
}

// putHeldCredential places cred in the §5.3 hold under host, time-bounded by
// credHoldTTL. The value is for immediate use only and is dropped on expiry and
// on Close — it is never logged or persisted.
func (s *Session) putHeldCredential(host string, cred directcred.Credential) {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	if s.hold == nil {
		s.hold = map[string]heldCred{}
	}
	s.hold[host] = heldCred{cred: cred, expiresAt: time.Now().Add(credHoldTTL)}
}

// markBlanked records that a credential was typed into backendNodeID, so Phase
// C Task C5's blanking pass can clear the field's value afterward.
func (s *Session) markBlanked(backendNodeID int64) {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	if s.blanked == nil {
		s.blanked = map[int64]bool{}
	}
	s.blanked[backendNodeID] = true
}

// markSecretField records that a secret (a vault credential or a human's
// code) is about to be typed into backendNodeID: it blanks the field for
// read/find/screenshot and records it against the document currently loaded,
// for approval screenshots. c must be the context of the browser operation
// that will insert the secret, so this runs under the browser lock and before
// the insert. If the document cannot be identified it returns an error and the
// caller must not insert: a field filled but recorded against no document
// would be missed by every later capture.
func (s *Session) markSecretField(c context.Context, backendNodeID int64) error {
	loader, err := mainFrameLoaderID(c)
	if err != nil {
		return err
	}
	s.recordSecretField(loader, backendNodeID)
	return nil
}

// recordSecretField is markSecretField once the document is known, for a
// caller that already holds the browser lock and has read the loader ID.
func (s *Session) recordSecretField(loader cdp.LoaderID, backendNodeID int64) {
	s.markBlanked(backendNodeID)
	s.credMu.Lock()
	defer s.credMu.Unlock()
	if s.filledByDoc == nil {
		s.filledByDoc = map[cdp.LoaderID]map[int64]bool{}
	}
	if s.filledByDoc[loader] == nil {
		s.filledByDoc[loader] = map[int64]bool{}
	}
	s.filledByDoc[loader][backendNodeID] = true
}

// filledNodesIn returns the backend node IDs a secret was typed into while
// the document loader was loaded. The returned slice is a copy.
func (s *Session) filledNodesIn(loader cdp.LoaderID) []int64 {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	out := make([]int64, 0, len(s.filledByDoc[loader]))
	for id := range s.filledByDoc[loader] {
		out = append(out, id)
	}
	return out
}

// filledInOtherDoc reports whether a secret was typed into a field of any
// document other than loader, so a history reload of that document (a new
// loader, its form refilled from session history) may show it unrecorded.
func (s *Session) filledInOtherDoc(loader cdp.LoaderID) bool {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	for l, nodes := range s.filledByDoc {
		if l != loader && len(nodes) > 0 {
			return true
		}
	}
	return false
}

// blankedNodes returns a snapshot of the backend node IDs a credential was
// typed into (for C5). The returned slice is a copy; the caller may mutate it.
func (s *Session) blankedNodes() []int64 {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	out := make([]int64, 0, len(s.blanked))
	for id := range s.blanked {
		out = append(out, id)
	}
	return out
}

// blankedSet returns a copy of the blanked backend-node-ID set, for
// buildSnapshot to redact by backendNodeID (spec §3.6). A copy, not the live
// map, so the snapshot build never races a concurrent markBlanked/clearBlanked.
func (s *Session) blankedSet() map[int64]bool {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	out := make(map[int64]bool, len(s.blanked))
	for id := range s.blanked {
		out[id] = true
	}
	return out
}

// anyBlanked reports whether at least one field is currently blanked — a
// credential placeholder was typed into it and the page has not navigated
// since. screenshot refuses while this is true (spec §3.6).
func (s *Session) anyBlanked() bool {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	return len(s.blanked) > 0
}

// clearBlanked drops the whole blanked set: every element it named was on a
// document that is now gone. Called alongside clearRefs ONLY on a genuine
// document replacement — navigate / back / a successful follow (which is a
// navigate) — because that is the one event that reliably detaches every prior
// backend node. It is deliberately the ONLY thing that un-blanks mid-session:
//
//   - submit does NOT call it: a submit may be intercepted by the page (an SPA
//     onsubmit that pushState's a new route while keeping the password input
//     mounted), so it is not a reliable "the fields are gone" signal.
//   - observation (read/find) does NOT prune by AX-tree presence either:
//     Chromium omits a display:none subtree from the accessibility tree, so a
//     field hidden by a tab/accordion/"show password" toggle — still in the DOM
//     with its typed value — would look gone and be re-exposed verbatim on
//     re-show. Over-blanking a field that really was removed mid-document (it
//     stays blanked until the next nav) is a harmless usability wart; this is
//     strictly fail-closed.
func (s *Session) clearBlanked() {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	s.blanked = map[int64]bool{}
	s.agentTyped = map[int64]string{}
}

// markAgentTyped records that the agent itself typed text into backendNodeID
// as plain text, so a snapshot may show the field's value while it is exactly
// that text. Recording WHAT was typed, not only that something was, is what
// keeps a type that never landed from revealing the value it failed to
// replace: a read-only field, a page that cancels the input, or a handler that
// puts the old value back all leave a value the agent did not type, and that
// value stays hidden. Cleared with the blanked set on navigation.
func (s *Session) markAgentTyped(backendNodeID int64, text string) {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	if s.agentTyped == nil {
		s.agentTyped = map[int64]string{}
	}
	s.agentTyped[backendNodeID] = text
}

// snapValues returns copies of the blanked and agent-typed sets for a
// snapshot.
func (s *Session) snapValues() snapValues {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	v := snapValues{blanked: make(map[int64]bool, len(s.blanked)), agentTyped: make(map[int64]string, len(s.agentTyped))}
	for id := range s.blanked {
		v.blanked[id] = true
	}
	for id, text := range s.agentTyped {
		v.agentTyped[id] = text
	}
	return v
}

// Close tears down the browser connection and its goroutines, and clears the
// credential hold and blanked-field set. Safe to call more than once. After
// Close a subsequent tool call reconnects lazily.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teardownLocked()
}

// teardownLocked cancels every context the connection holds and marks the
// session disconnected. Dropping a live connection loses the page, so its refs
// are cleared and pageLost is set. Must be called with s.mu held.
func (s *Session) teardownLocked() {
	if s.connected {
		s.clearRefs()
		s.pageLost = true
	}
	if s.browseCl != nil {
		s.browseCl()
		s.browseCl = nil
	}
	if s.allocStop != nil {
		s.allocStop()
		s.allocStop = nil
	}
	if s.rootStop != nil {
		s.rootStop()
		s.rootStop = nil
	}
	s.rootCtx = nil
	s.browseCtx = nil
	s.connected = false
	// The localStorage seed script went with the target; the next connection
	// registers it again. Cookies are browser-wide: the next connection reads
	// which Chrome it reached, and restores them only if that is a new one.
	s.seedRegistered = false
	s.browserID = ""

	// Drop every held credential and the blanked set: a closed session must
	// leave no plaintext secret in memory. credMu is taken after mu here; no
	// other path takes them in the opposite order.
	s.credMu.Lock()
	s.hold = map[string]heldCred{}
	s.blanked = map[int64]bool{}
	s.filledByDoc = map[cdp.LoaderID]map[int64]bool{}
	s.credMu.Unlock()
}

// maxNotedHosts bounds the hosts remembered per call arguments.
const maxNotedHosts = 16

func (s *Session) noteAuthorizedHost(key, host string) {
	s.pressMu.Lock()
	defer s.pressMu.Unlock()
	if s.authorizedHosts == nil {
		s.authorizedHosts = map[string][]string{}
	}
	hs := append(s.authorizedHosts[key], host)
	if len(hs) > maxNotedHosts {
		hs = hs[len(hs)-maxNotedHosts:]
	}
	s.authorizedHosts[key] = hs
}

// takeAuthorizedHost returns and forgets the most recent host noted for key.
// noted=false means the call was never authorized through NamedArgs: a direct
// Execute, as in tests, or a class whose tool authorization is disabled, where
// no host was ever checked to pin to. With authorization on, dispatch always
// runs NamedArgs first, on the same envelope-reduced arguments Execute keys by.
func (s *Session) takeAuthorizedHost(key string) (host string, noted bool) {
	s.pressMu.Lock()
	defer s.pressMu.Unlock()
	hs := s.authorizedHosts[key]
	if len(hs) == 0 {
		return "", false
	}
	host = hs[len(hs)-1]
	if len(hs) == 1 {
		delete(s.authorizedHosts, key)
	} else {
		s.authorizedHosts[key] = hs[:len(hs)-1]
	}
	return host, true
}
