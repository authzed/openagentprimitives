package browser

// screenshot_navigation_chrome_test.go proves an approval screenshot keeps a
// typed secret painted over across the navigations that leave its document on
// screen (a fragment or history.pushState navigation) or bring it back (a
// back-forward cache restore). navigate, follow and back clear the blanked
// set, so a capture that painted only that set showed these fields in plain
// text. Skipped with a reason when no Chrome binary is present.

import (
	"bytes"
	"context"
	"image/png"
	"net/http"
	"testing"
	"time"

	"github.com/chromedp/cdproto/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// navigationGlyphSite serves the red-on-white field page at "/", with a link
// to an in-page anchor and a link to a second page, and that second page at
// "/other". Neither page has an unload handler or a no-store header, so Chrome
// may keep "/" in its back-forward cache.
func navigationGlyphSite() http.Handler {
	return navigationGlyphSiteWith("")
}

// navigationGlyphSiteWith is navigationGlyphSite with extra markup (a script)
// on the field page.
func navigationGlyphSiteWith(extra string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", glyphFieldPage(`height:40px;padding:0;font-size:24px;`,
		`<a href="#help" style="position:absolute;left:400px;top:10px;">Help</a>`+
			`<a href="/other" style="position:absolute;left:480px;top:10px;">Other</a>`+
			`<p id="help" style="position:absolute;left:400px;top:140px;margin:0;">help text</p>`+extra))
	mux.HandleFunc("/other", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><body style="background:#ffffff;">` +
			`<p>another page</p></body></html>`))
	})
	return mux
}

// navigationRedactFixture boots the chrome fixture in act mode with a login
// catalog for the fixture site and a human-step requester that answers a code
// request, so a secret can be typed either way.
func navigationRedactFixture(t *testing.T) (tools []agenttool.Tool, sess *Session, siteBase string) {
	t.Helper()
	return navigationRedactFixtureWith(t, navigationGlyphSite())
}

// navigationRedactFixtureWith is navigationRedactFixture over site.
func navigationRedactFixtureWith(t *testing.T, site http.Handler) (tools []agenttool.Tool, sess *Session, siteBase string) {
	t.Helper()
	fx := startFixture(t, site)
	fx.rt.Spec.Interaction = "act"
	fx.rt.IdentityName = "site-identity"
	fx.rt.Catalog = []spiceboxv1alpha1.BrowserLoginRef{{
		ID:    "login-site",
		Label: "Site",
		Hosts: []spiceboxv1alpha1.BrowserLoginHost{{Host: "site.test"}},
	}}
	ff := &fakeFetcher{}
	hs := &fakeHumanStep{codeOutcome: HumanStepCodeOutcome{Approved: true, Code: "123456", DecidedBy: "approver"}}
	var err error
	tools, err = Synthesize(fx.rt, fx.gateURL, chromeToken, false, ff.fetch(), hs, nil)
	require.NoError(t, err)
	require.NotEmpty(t, tools)
	for _, tl := range tools {
		tl.(*browserTool).offerCode = true
	}
	sess = tools[0].(*browserTool).sess
	t.Cleanup(func() { sess.Close() })
	return tools, sess, fx.siteBase
}

// evalPage evaluates expr in the current page and returns its JSON value.
func evalPage(t *testing.T, sess *Session, expr string) string {
	t.Helper()
	var out string
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, sess.do(ctx, shortTimeout, func(c context.Context) error {
		return runAction(c, func(ac context.Context) error {
			r, exc, err := runtime.Evaluate(expr).Do(ac)
			if err != nil {
				return err
			}
			require.Nil(t, exc, "evaluate %q threw", expr)
			if r != nil {
				out = string(r.Value)
			}
			return nil
		})
	}))
	return out
}

func TestCaptureRedacted_NavigationKeepsVisibleFieldRedacted(t *testing.T) {
	fillers := []struct {
		name string
		fill func(t *testing.T, tools []agenttool.Tool, ref string)
	}{
		{
			name: "credential typed",
			fill: func(t *testing.T, tools []agenttool.Tool, ref string) {
				res := run(t, toolBy(t, tools, "type"), map[string]any{"ref": ref, "text": "{{login.site.test.username}}"})
				require.False(t, res.IsError, "type: %s", res.Content)
			},
		},
		{
			name: "human's code entered",
			fill: func(t *testing.T, tools []agenttool.Tool, ref string) {
				res := run(t, toolBy(t, tools, "request_human_step"), map[string]any{"kind": "code", "prompt": "enter the code", "ref": ref})
				require.False(t, res.IsError, "request_human_step: %s", res.Content)
			},
		},
	}
	navigations := []struct {
		name string
		// fieldStillShown is whether the typed value is still on screen after
		// the navigation; when it is, the test first proves that, so a case
		// that silently loaded a fresh page cannot pass for the wrong reason.
		fieldStillShown bool
		nav             func(t *testing.T, tools []agenttool.Tool, sess *Session, siteBase string)
	}{
		{
			name:            "follow an in-page #fragment link: field stays painted over",
			fieldStillShown: true,
			nav: func(t *testing.T, tools []agenttool.Tool, _ *Session, _ string) {
				res := run(t, toolBy(t, tools, "follow"), map[string]any{"ref": refByName(t, tools, "Help")})
				require.False(t, res.IsError, "follow: %s", res.Content)
			},
		},
		{
			name:            "navigate to /#fragment: field stays painted over",
			fieldStillShown: true,
			nav: func(t *testing.T, tools []agenttool.Tool, _ *Session, siteBase string) {
				res := run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/#help"})
				require.False(t, res.IsError, "navigate: %s", res.Content)
			},
		},
		{
			name:            "follow to another page then back (back-forward cache): field stays painted over",
			fieldStillShown: true,
			nav: func(t *testing.T, tools []agenttool.Tool, _ *Session, _ string) {
				res := run(t, toolBy(t, tools, "follow"), map[string]any{"ref": refByName(t, tools, "Other")})
				require.False(t, res.IsError, "follow: %s", res.Content)
				res = run(t, toolBy(t, tools, "back"), map[string]any{})
				require.False(t, res.IsError, "back: %s", res.Content)
			},
		},
		{
			name:            "pushState then back: field stays painted over",
			fieldStillShown: true,
			nav: func(t *testing.T, tools []agenttool.Tool, sess *Session, _ string) {
				evalPage(t, sess, `history.pushState({}, "", "/step2")`)
				res := run(t, toolBy(t, tools, "back"), map[string]any{})
				require.False(t, res.IsError, "back: %s", res.Content)
			},
		},
		{
			name: "navigate to a different page: capture still succeeds",
			nav: func(t *testing.T, tools []agenttool.Tool, _ *Session, siteBase string) {
				res := run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/other"})
				require.False(t, res.IsError, "navigate: %s", res.Content)
			},
		},
	}
	for _, f := range fillers {
		for _, n := range navigations {
			t.Run(f.name+", "+n.name, func(t *testing.T) {
				tools, sess, siteBase := navigationRedactFixture(t)
				require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/"}).IsError)
				secretRef := refByName(t, tools, "SecretField")
				entry, ok := sess.lookupRef(secretRef)
				require.True(t, ok)
				// The field is absolutely positioned and the page does not
				// scroll, so its box before the navigation is where its glyphs
				// are after it. Counting only there keeps antialiased page
				// text elsewhere from reading as a leak.
				border := borderBoxScreenshotRect(t, sess, entry.backendNodeID)
				require.False(t, border.Empty())
				f.fill(t, tools, secretRef)

				n.nav(t, tools, sess, siteBase)
				if n.fieldStillShown {
					require.Equal(t, "true", evalPage(t, sess,
						`(function(){var e=document.getElementById("secret");return !!e && e.value.length>0;})()`),
						"precondition: the typed value must still be on screen after the navigation")
				}

				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				shot, err := sess.CaptureRedacted(ctx)
				require.NoError(t, err, "the capture must succeed")
				img, err := png.Decode(bytes.NewReader(shot))
				require.NoError(t, err)
				assert.Zero(t, redPixels(img, border), "no glyph pixel of the typed secret may be visible in the field's box %v", border)
			})
		}
	}
}

// noStore serves h with Cache-Control: no-store, so Chrome keeps no page of it
// in its back-forward cache and `back` loads a new document, refilling its
// form from session history.
func noStore(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

// TestCaptureRedacted_HistoryReloadNeverShowsTypedSecret pins the case the
// loader-keyed record cannot see: `back` to a page Chrome reloads loads a new
// document whose field is refilled with the typed secret, and nothing was
// recorded against that document. The capture must fail closed or show the
// field painted over (Chrome may still serve the page from a cache), including
// when the page lies about how it was loaded.
func TestCaptureRedacted_HistoryReloadNeverShowsTypedSecret(t *testing.T) {
	fillers := []struct {
		name string
		fill func(t *testing.T, tools []agenttool.Tool, ref string)
	}{
		{
			name: "credential typed",
			fill: func(t *testing.T, tools []agenttool.Tool, ref string) {
				res := run(t, toolBy(t, tools, "type"), map[string]any{"ref": ref, "text": "{{login.site.test.username}}"})
				require.False(t, res.IsError, "type: %s", res.Content)
			},
		},
		{
			name: "human's code entered",
			fill: func(t *testing.T, tools []agenttool.Tool, ref string) {
				res := run(t, toolBy(t, tools, "request_human_step"), map[string]any{"kind": "code", "prompt": "enter the code", "ref": ref})
				require.False(t, res.IsError, "request_human_step: %s", res.Content)
			},
		},
	}
	sites := []struct {
		name string
		site http.Handler
	}{
		{name: "no-store page", site: noStore(navigationGlyphSite())},
		{name: "no-store page that replaces performance.getEntriesByType", site: noStore(navigationGlyphSiteWith(
			`<script>performance.getEntriesByType=function(){return [{type:"navigate"}];};</script>`))},
	}
	for _, f := range fillers {
		for _, st := range sites {
			t.Run(f.name+", "+st.name+": back never shows the secret", func(t *testing.T) {
				tools, sess, siteBase := navigationRedactFixtureWith(t, st.site)
				require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/"}).IsError)
				secretRef := refByName(t, tools, "SecretField")
				entry, ok := sess.lookupRef(secretRef)
				require.True(t, ok)
				border := borderBoxScreenshotRect(t, sess, entry.backendNodeID)
				require.False(t, border.Empty())
				f.fill(t, tools, secretRef)

				res := run(t, toolBy(t, tools, "follow"), map[string]any{"ref": refByName(t, tools, "Other")})
				require.False(t, res.IsError, "follow: %s", res.Content)
				res = run(t, toolBy(t, tools, "back"), map[string]any{})
				require.False(t, res.IsError, "back: %s", res.Content)
				require.Eventually(t, func() bool {
					return evalPage(t, sess, `(function(){var e=document.getElementById("secret");return !!e && e.value.length>0;})()`) == "true"
				}, 10*time.Second, 100*time.Millisecond, "precondition: the reloaded field must be refilled with the typed value")

				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				shot, err := sess.CaptureRedacted(ctx)
				if err != nil {
					assert.Nil(t, shot, "a refused capture ships no bytes")
					return
				}
				img, err := png.Decode(bytes.NewReader(shot))
				require.NoError(t, err)
				assert.Zero(t, redPixels(img, border), "no glyph pixel of the typed secret may be visible in the field's box %v", border)
			})
		}
	}
}
