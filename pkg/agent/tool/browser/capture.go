package browser

// capture.go implements Phase C Task C9's `persistent` session-state round trip:
// after each acting call and on graceful stop, a credentialed browser's cookies
// and localStorage are captured through the DevTools Storage + DOMStorage domains
// and written to a per-session Secret (the StateStore seam); on the first attach
// after a pod boot they are re-injected, so a login survives idle reap and wake
// (spec §2.3, §5.5).
//
// The runner is the SOLE writer of that Secret; the operator creates it empty and
// keeps it across reap. An `ephemeral` toolbox passes a nil StateStore to
// Synthesize, so every function here short-circuits and nothing is ever captured
// or injected.
//
// Failure policy (repo rule: never silently drop errors, but a capture/inject
// failure must not crash the turn): every function returns its error with host
// context so the Session's best-effort callers can LOG it and CONTINUE — the next
// acting call, or the SIGTERM capture, retries. Nothing here fails a tool result.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/domstorage"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

// StateStore is the runner-side seam the browser Session persists captured state
// through. Load returns the last-saved blob (nil, nil when the Secret is empty —
// a first boot), Save overwrites it. The production implementation
// (internal/cmd/runner) reads and updates the per-session state Secret via the
// Kubernetes client; a nil StateStore means an `ephemeral` toolbox and disables
// capture/inject entirely.
type StateStore interface {
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, data []byte) error
}

// stateCookie is the JSON-serializable projection of one cookie we persist. It
// mirrors the subset of network.Cookie that network.CookieParam can round-trip
// back into Chrome on inject — Size/Session/PartitionKeyOpaque and similar
// read-only fields are intentionally dropped.
type stateCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires,omitempty"` // seconds since epoch; <=0 is a session cookie
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	SameSite string  `json:"sameSite,omitempty"`
}

// originStorage is one origin's localStorage snapshot.
type originStorage struct {
	Origin string            `json:"origin"`
	Local  map[string]string `json:"local,omitempty"`
}

// stateBlob is the whole persisted browser session state: the cookie jar plus a
// per-origin localStorage map. It is what gets JSON-marshaled into the state
// Secret. It carries session-bearer material, so like a credential it is never
// logged and lives only in the per-session Secret.
type stateBlob struct {
	Cookies []stateCookie   `json:"cookies,omitempty"`
	Origins []originStorage `json:"origins,omitempty"`
}

// captureInto reads the browser's cookie jar (Storage.getCookies — browser-wide,
// so it covers every allowed origin the session visited) and the CURRENT page's
// localStorage (DOMStorage, scoped to the page we just acted on). ctx MUST already
// be bound to the chromedp browser context. The cookie jar is captured whole: the
// gate constrains egress to the toolbox's effective sites, so every cookie present
// is already an allowed-site cookie, and capturing the full jar avoids dropping a
// login cookie set on a parent domain.
func captureInto(ctx context.Context, out *stateBlob) error {
	return runAction(ctx, func(ac context.Context) error {
		cookies, err := storage.GetCookies().Do(ac)
		if err != nil {
			return fmt.Errorf("get cookies: %w", err)
		}
		out.Cookies = out.Cookies[:0]
		for _, c := range cookies {
			out.Cookies = append(out.Cookies, stateCookie{
				Name:     c.Name,
				Value:    c.Value,
				Domain:   c.Domain,
				Path:     c.Path,
				Expires:  c.Expires,
				HTTPOnly: c.HTTPOnly,
				Secure:   c.Secure,
				SameSite: c.SameSite.String(),
			})
		}

		// Current origin's localStorage. about:blank / no page reports "null", which
		// is not a capturable origin — leave Origins untouched in that case.
		var origin string
		if err := chromedp.Evaluate(`location.origin`, &origin).Do(ac); err != nil {
			return fmt.Errorf("read current origin: %w", err)
		}
		if origin == "" || origin == "null" {
			return nil
		}
		if err := domstorage.Enable().Do(ac); err != nil {
			return fmt.Errorf("enable DOMStorage: %w", err)
		}
		items, err := domstorage.GetDOMStorageItems(&domstorage.StorageID{
			SecurityOrigin: origin,
			IsLocalStorage: true,
		}).Do(ac)
		if err != nil {
			return fmt.Errorf("get localStorage for %q: %w", origin, err)
		}
		local := make(map[string]string, len(items))
		for _, kv := range items {
			if len(kv) == 2 {
				local[kv[0]] = kv[1]
			}
		}
		out.Origins = []originStorage{{Origin: origin, Local: local}}
		return nil
	})
}

// restoreMissingCookies writes back the saved cookies the live jar does not
// already hold. It runs when a connection reaches a Chrome instance the saved
// cookies were not yet restored into: a pod boot, or a Chrome restart. A
// restarted Chrome reloads its persistent cookies from the profile but loses
// every session cookie, so the saved ones fill exactly that gap. A cookie the
// live jar already holds (same name, domain and path) is left alone, since the
// live one is the newer of the two.
//
// ctx MUST already be bound to the chromedp browser context. Best-effort: a
// failure is returned with context so the caller can log and continue — a missing
// restore means the model re-logs-in (spec §5.5), never a crash.
func restoreMissingCookies(ctx context.Context, blob stateBlob) error {
	if len(blob.Cookies) == 0 {
		return nil
	}
	var live []*network.Cookie
	if err := runAction(ctx, func(ac context.Context) error {
		var err error
		live, err = storage.GetCookies().Do(ac)
		return err
	}); err != nil {
		return fmt.Errorf("get live cookies: %w", err)
	}
	return injectCookies(ctx, stateBlob{Cookies: missingCookies(blob.Cookies, live)})
}

// cookieKey identifies a cookie the way the browser does: two cookies with
// the same name, domain and path are the same cookie.
type cookieKey struct{ name, domain, path string }

// missingCookies returns the saved cookies the live jar does not hold.
func missingCookies(saved []stateCookie, live []*network.Cookie) []stateCookie {
	held := make(map[cookieKey]bool, len(live))
	for _, c := range live {
		if c != nil {
			held[cookieKey{c.Name, c.Domain, c.Path}] = true
		}
	}
	var out []stateCookie
	for _, c := range saved {
		if !held[cookieKey{c.Name, c.Domain, c.Path}] {
			out = append(out, c)
		}
	}
	return out
}

// injectCookies writes cookies into the browser via Storage.setCookies. The jar
// is browser-wide, so it lands BEFORE any navigation (the login-bearer path that
// must be in place before the first tool runs) and survives a reconnect to a
// new target. Called through restoreMissingCookies.
func injectCookies(ctx context.Context, blob stateBlob) error {
	if len(blob.Cookies) == 0 {
		return nil
	}
	return runAction(ctx, func(ac context.Context) error {
		params := make([]*network.CookieParam, 0, len(blob.Cookies))
		for _, c := range blob.Cookies {
			p := &network.CookieParam{
				Name:     c.Name,
				Value:    c.Value,
				Domain:   c.Domain,
				Path:     c.Path,
				Secure:   c.Secure,
				HTTPOnly: c.HTTPOnly,
				SameSite: network.CookieSameSite(c.SameSite),
			}
			if c.Expires > 0 {
				exp := cdp.TimeSinceEpoch(time.Unix(0, int64(c.Expires*float64(time.Second))))
				p.Expires = &exp
			}
			params = append(params, p)
		}
		if err := storage.SetCookies(params).Do(ac); err != nil {
			return fmt.Errorf("set cookies: %w", err)
		}
		return nil
	})
}

// registerLocalStorageSeed restores a saved blob's localStorage.
// DOMStorage.setDOMStorageItem only works for an origin whose frame is currently
// loaded ("Frame not found" otherwise), and at attach we are on about:blank, so
// instead a Page new-document script is registered that seeds each origin's
// localStorage keys the first time that origin loads. It seeds SEED-IF-ABSENT
// (only a key the live localStorage does not already have), so a login the model
// performs mid-session is never clobbered by a later navigation re-running the
// script; capture-after-acting keeps the Secret current regardless.
//
// The script belongs to the TARGET (the tab), not the browser, so it is gone
// with the tab Close tears down and must be registered again on every new one.
// A tab that never had it would load the origin with empty localStorage, and the
// next capture would save that emptiness over the stored keys.
//
// ctx MUST already be bound to the chromedp browser context. Failures are
// returned with context, as for injectCookies.
func registerLocalStorageSeed(ctx context.Context, blob stateBlob) error {
	src := localStorageSeedScript(blob.Origins)
	if src == "" {
		return nil
	}
	return runAction(ctx, func(ac context.Context) error {
		if err := page.Enable().Do(ac); err != nil {
			return fmt.Errorf("enable Page: %w", err)
		}
		if _, err := page.AddScriptToEvaluateOnNewDocument(src).Do(ac); err != nil {
			return fmt.Errorf("register localStorage seed script: %w", err)
		}
		return nil
	})
}

// localStorageSeedScript builds the new-document JS that seeds each origin's saved
// localStorage keys (seed-if-absent) on load. Returns "" when there is nothing to
// seed. The per-origin map is JSON-embedded, so arbitrary key/value bytes need no
// manual escaping.
func localStorageSeedScript(origins []originStorage) string {
	data := map[string]map[string]string{}
	for _, o := range origins {
		if len(o.Local) > 0 {
			data[o.Origin] = o.Local
		}
	}
	if len(data) == 0 {
		return ""
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	// SEED-IF-ABSENT: only set a key the page does not already hold, so a
	// mid-session write survives a later navigation that re-runs this script.
	return `(function(){try{var S=` + string(raw) +
		`;var d=S[location.origin];if(d){for(var k in d){if(localStorage.getItem(k)===null){localStorage.setItem(k,d[k]);}}}}catch(e){}})();`
}

// mergeBlob folds a freshly-captured blob into the prior saved blob. Cookies are
// replaced wholesale (captureInto reads the full live jar, so the capture IS the
// current truth), while localStorage is merged by origin: a capture only ever
// carries the CURRENT page's origin, so the other origins' snapshots from prior
// turns must be preserved rather than clobbered. Origins are kept in order of
// last capture, least recent first: the captured origin moves to the end, which
// is the order boundBlob drops them in.
func mergeBlob(prior, captured stateBlob) stateBlob {
	merged := stateBlob{Cookies: captured.Cookies}
	recaptured := map[string]bool{}
	for _, o := range captured.Origins {
		recaptured[o.Origin] = true
	}
	for _, o := range prior.Origins {
		if !recaptured[o.Origin] {
			merged.Origins = append(merged.Origins, o)
		}
	}
	merged.Origins = append(merged.Origins, captured.Origins...) // captured wins for its origin
	return merged
}

// maxStateBlobBytes bounds the persisted blob. The API server refuses a Secret
// whose data totals more than 1 MiB, and the blob is that Secret's only key, so
// an unbounded blob would make every later save fail and no later login would
// ever be persisted. The margin under 1 MiB leaves room for the Secret's other
// bytes.
const maxStateBlobBytes = 900 * 1024

// boundBlob marshals b, dropping the least recently captured origins' storage
// (the front of b.Origins) until it fits within limit. The most recently
// captured origin — the page just acted on — is never dropped: if the cookie jar
// and that origin alone exceed limit, nothing fits that is worth saving, and an
// error says so. dropped names the origins left out, for the caller to log.
func boundBlob(b stateBlob, limit int) (data []byte, dropped []string, err error) {
	for {
		data, err = marshalBlob(b)
		if err != nil {
			return nil, dropped, err
		}
		if len(data) <= limit {
			return data, dropped, nil
		}
		if len(b.Origins) <= 1 {
			return nil, dropped, fmt.Errorf("browser state is %d bytes with only the current page's storage, over the %d-byte limit; not saved", len(data), limit)
		}
		dropped = append(dropped, b.Origins[0].Origin)
		b.Origins = b.Origins[1:]
	}
}

// marshalBlob / unmarshalBlob isolate the JSON contract the state Secret holds.
func marshalBlob(b stateBlob) ([]byte, error) { return json.Marshal(b) }

func unmarshalBlob(data []byte) (stateBlob, error) {
	var b stateBlob
	if len(data) == 0 {
		return b, nil
	}
	err := json.Unmarshal(data, &b)
	return b, err
}
