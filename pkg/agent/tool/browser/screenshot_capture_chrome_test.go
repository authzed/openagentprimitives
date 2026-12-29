package browser

// screenshot_capture_chrome_test.go is the real redaction proof against a live
// Chrome (startFixture, chrome_test.go): serve a page with a solid-red text
// input, type a credential into it through the REAL fill path so the field is
// marked blanked, call CaptureRedacted, and prove the field's region is painted
// black in the returned PNG while the rest of the page is untouched. Skipped
// with a reason when no Chrome binary is present (spec §7).

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// redactSecretPage serves a single text input painted solid red (both
// background and text color) and absolutely positioned at a known spot, large
// enough that its box is unambiguous. A credential typed into it is therefore a
// red rectangle in the screenshot; after redaction it must be a BLACK
// rectangle. The page background is explicit white so a control sample outside
// the field proves the redaction was targeted, not a blanket blackout.
func redactSecretPage() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><head><style>` +
			`html,body{margin:0;padding:0;background:#ffffff;}` +
			`#secret{position:absolute;left:40px;top:40px;width:240px;height:60px;` +
			`padding:0;background:#ff0000;color:#ff0000;border:0;outline:0;font-size:24px;}` +
			`</style></head><body>` +
			`<form><input id="secret" type="text" aria-label="SecretField"></form>` +
			`</body></html>`))
	})
}

// browserRedactFixture boots the chrome fixture in act mode with a one-entry
// catalog for the fixture site, returning the synthesized tools, the shared
// session (for the blanked set + box resolution), and the site base URL.
func browserRedactFixture(t *testing.T, page http.Handler) (tools []agenttool.Tool, sess *Session, siteBase string) {
	t.Helper()
	fx := startFixture(t, page)
	fx.rt.Spec.Interaction = "act"
	fx.rt.IdentityName = "site-identity"
	fx.rt.Catalog = []spiceboxv1alpha1.BrowserLoginRef{{
		ID:    "login-site",
		Label: "Site",
		Hosts: []spiceboxv1alpha1.BrowserLoginHost{{Host: "site.test"}},
	}}
	ff := &fakeFetcher{}
	var err error
	tools, err = Synthesize(fx.rt, fx.gateURL, chromeToken, false, ff.fetch(), nil, nil, false)
	require.NoError(t, err)
	require.NotEmpty(t, tools)
	sess = tools[0].(*browserTool).sess
	t.Cleanup(func() { sess.Close() })
	return tools, sess, fx.siteBase
}

// TestCaptureRedacted_CoversBlankedField is the Task 2 keystone: a credential is
// typed into a field through the real fill path (which marks it blanked), and a
// subsequent CaptureRedacted paints that field's region solid black — proving no
// typed secret survives into the screenshot bytes — while leaving the rest of the
// page untouched.
func TestCaptureRedacted_CoversBlankedField(t *testing.T) {
	tools, sess, siteBase := browserRedactFixture(t, redactSecretPage())

	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/"}).IsError)

	secretRef := refByName(t, tools, "SecretField")

	// Type a credential placeholder into the field via the REAL fill path; this
	// marks the field blanked exactly like any filled credential.
	typed := run(t, toolBy(t, tools, "type"), map[string]any{"ref": secretRef, "text": "{{login.site.test.username}}"})
	require.False(t, typed.IsError, "type into secret field: %s", typed.Content)
	require.Len(t, sess.blankedNodes(), 1, "the typed-into field must be marked blanked")

	// Resolve the field's screenshot-space rect the same way CaptureRedacted does
	// (border box scaled by DPR), so the sample points land inside the redacted
	// region on a HiDPI display as well.
	entry, ok := sess.lookupRef(secretRef)
	require.True(t, ok, "the typed ref must still resolve (no navigation)")
	rect := fieldScreenshotRect(t, sess, entry.backendNodeID)
	require.False(t, rect.Empty(), "the field box must resolve to a non-empty rect")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shot, err := sess.CaptureRedacted(ctx)
	require.NoError(t, err, "CaptureRedacted must succeed with a resolvable blanked field")
	require.NotEmpty(t, shot, "a redacted screenshot must have bytes")

	img, err := png.Decode(bytes.NewReader(shot))
	require.NoError(t, err)

	// Every sampled pixel across the field's region must be opaque black — the red
	// secret rectangle is gone (the brief's uniform-fill-color assertion).
	for _, p := range samplePoints(rect) {
		r, g, b, a := img.At(p.X, p.Y).RGBA()
		assert.True(t, r == 0 && g == 0 && b == 0 && a == 0xffff,
			"field pixel (%d,%d) must be redacted black, got r=%d g=%d b=%d a=%d", p.X, p.Y, r, g, b, a)
	}

	// Control: a pixel at the top-left page background, well outside the field,
	// must be untouched white — redaction is targeted, not a blanket blackout.
	cr, cg, cb, _ := img.At(2, 2).RGBA()
	assert.True(t, cr == 0xffff && cg == 0xffff && cb == 0xffff,
		"the page background outside the field must be untouched, got r=%d g=%d b=%d", cr, cg, cb)
}

// fieldScreenshotRect resolves backendNodeID's border box and scales it to
// screenshot pixels exactly as CaptureRedacted does, so a test's sample points
// match the production redacted region regardless of device pixel ratio.
func fieldScreenshotRect(t *testing.T, sess *Session, backendNodeID int64) image.Rectangle {
	t.Helper()
	var rect image.Rectangle
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, sess.do(ctx, shortTimeout, func(c context.Context) error {
		var dpr float64 = 1
		if err := runAction(c, func(ac context.Context) error {
			r, _, e := runtime.Evaluate("window.devicePixelRatio").Do(ac)
			if e == nil && r != nil && r.Value != nil {
				_ = json.Unmarshal(r.Value, &dpr)
			}
			return nil
		}); err != nil {
			return err
		}
		var box *dom.BoxModel
		if err := runAction(c, func(ac context.Context) error {
			var e error
			box, e = dom.GetBoxModel().WithBackendNodeID(cdp.BackendNodeID(backendNodeID)).Do(ac)
			return e
		}); err != nil {
			return err
		}
		rect = boxFromModelScaled(box, dpr)
		return nil
	}))
	return rect
}

// samplePoints returns the center plus the four inset corners of r, staying a
// few pixels inside each edge to avoid border antialiasing.
func samplePoints(r image.Rectangle) []image.Point {
	const inset = 4
	minX, minY := r.Min.X+inset, r.Min.Y+inset
	maxX, maxY := r.Max.X-inset-1, r.Max.Y-inset-1
	cx, cy := (r.Min.X+r.Max.X)/2, (r.Min.Y+r.Max.Y)/2
	return []image.Point{
		{X: cx, Y: cy},
		{X: minX, Y: minY},
		{X: maxX, Y: minY},
		{X: minX, Y: maxY},
		{X: maxX, Y: maxY},
	}
}

// TestCaptureRedacted_SeesAFieldMarkedWhileItWaited pins the ordering the
// redaction depends on: a field marked blanked by an operation that held the
// session lock while the capture was waiting for it must still be redacted.
// The capture reads the blanked set only once it holds the lock; reading it
// before, it would miss the field and ship the credential.
func TestCaptureRedacted_SeesAFieldMarkedWhileItWaited(t *testing.T) {
	tools, sess, siteBase := browserRedactFixture(t, redactSecretPage())
	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/"}).IsError)
	secretRef := refByName(t, tools, "SecretField")
	entry, ok := sess.lookupRef(secretRef)
	require.True(t, ok)
	rect := fieldScreenshotRect(t, sess, entry.backendNodeID)
	require.Empty(t, sess.blankedNodes(), "nothing is blanked yet")
	var loader cdp.LoaderID
	require.NoError(t, sess.do(context.Background(), shortTimeout, func(c context.Context) error {
		var err error
		loader, err = mainFrameLoaderID(c)
		return err
	}))

	// Stand in for a type operation: hold the session lock, start a capture
	// (which must wait), then mark the field and release.
	sess.mu.Lock()
	type result struct {
		shot []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		shot, err := sess.CaptureRedacted(ctx)
		done <- result{shot, err}
	}()
	time.Sleep(300 * time.Millisecond) // let the capture reach the lock
	sess.recordSecretField(loader, entry.backendNodeID)
	sess.mu.Unlock()

	res := <-done
	require.NoError(t, res.err)
	img, err := png.Decode(bytes.NewReader(res.shot))
	require.NoError(t, err)
	for _, p := range samplePoints(rect) {
		r, g, b, _ := img.At(p.X, p.Y).RGBA()
		assert.True(t, r == 0 && g == 0 && b == 0, "field pixel (%d,%d) must be redacted, got r=%d g=%d b=%d", p.X, p.Y, r, g, b)
	}
}

// glyphFieldPage serves one text input, red text on a white field, with the
// given extra style, plus an optional script. Unlike redactSecretPage the field
// is red ONLY where glyphs are drawn, so a red pixel in the capture is typed
// text that escaped redaction.
func glyphFieldPage(style, script string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><head><style>` +
			`html,body{margin:0;padding:0;background:#ffffff;}` +
			`#secret{position:absolute;left:40px;top:60px;width:300px;` +
			`background:#ffffff;color:#ff0000;caret-color:transparent;border:0;outline:0;` + style + `}` +
			`</style></head><body>` +
			`<form><input id="secret" type="text" aria-label="SecretField"></form>` +
			script +
			`</body></html>`))
	})
}

// borderBoxScreenshotRect resolves backendNodeID's BORDER quad in screenshot
// pixels directly, independent of boxFromModelScaled, so a test can prove the
// whole visible control is covered whatever quad the production code picks.
func borderBoxScreenshotRect(t *testing.T, sess *Session, backendNodeID int64) image.Rectangle {
	t.Helper()
	var rect image.Rectangle
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, sess.do(ctx, shortTimeout, func(c context.Context) error {
		var dpr float64 = 1
		if err := runAction(c, func(ac context.Context) error {
			r, _, e := runtime.Evaluate("window.devicePixelRatio").Do(ac)
			if e == nil && r != nil && r.Value != nil {
				_ = json.Unmarshal(r.Value, &dpr)
			}
			return nil
		}); err != nil {
			return err
		}
		return runAction(c, func(ac context.Context) error {
			box, e := dom.GetBoxModel().WithBackendNodeID(cdp.BackendNodeID(backendNodeID)).Do(ac)
			if e != nil {
				return e
			}
			rect = boxFromModelScaled(&dom.BoxModel{Border: box.Border}, dpr)
			return nil
		})
	}))
	return rect
}

// redPixels counts strongly red pixels inside r: glyphs of the red-on-white
// field that were not painted over.
func redPixels(img image.Image, r image.Rectangle) int {
	n := 0
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			cr, cg, cb, _ := img.At(x, y).RGBA()
			if cr > 0x8000 && cg < 0x6000 && cb < 0x6000 {
				n++
			}
		}
	}
	return n
}

// A short input with a large font draws its glyphs beyond the content box,
// into the padding band. The redaction must cover the whole border box, or the
// overflowing parts of a typed credential stay readable.
func TestCaptureRedacted_CoversPaddingBandOverflow(t *testing.T) {
	tools, sess, siteBase := browserRedactFixture(t,
		glyphFieldPage(`height:18px;padding:10px;font-size:34px;box-sizing:content-box;`, ""))
	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/"}).IsError)
	secretRef := refByName(t, tools, "SecretField")
	typed := run(t, toolBy(t, tools, "type"), map[string]any{"ref": secretRef, "text": "{{login.site.test.username}}"})
	require.False(t, typed.IsError, "type into secret field: %s", typed.Content)

	entry, ok := sess.lookupRef(secretRef)
	require.True(t, ok)
	border := borderBoxScreenshotRect(t, sess, entry.backendNodeID)
	require.False(t, border.Empty())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shot, err := sess.CaptureRedacted(ctx)
	require.NoError(t, err)
	img, err := png.Decode(bytes.NewReader(shot))
	require.NoError(t, err)
	assert.Zero(t, redPixels(img, border), "no glyph pixel of the typed credential may survive anywhere in the field's border box %v", border)
}

// A credential type that runs beside a capture (the runner dispatches a
// turn's tool calls concurrently, and an approval-needing call captures while
// its sibling types) must never yield a screenshot with the credential in
// plaintext. The page's input handler blocks on a synchronous request the test
// controls, so the capture is deterministically started while the credential
// is being inserted, then let through once the insert finishes.
func TestCaptureRedacted_ConcurrentTypeIsRedacted(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	page := glyphFieldPage(`height:40px;padding:0;font-size:24px;`,
		`<script>document.getElementById("secret").addEventListener("input",function(){`+
			`var x=new XMLHttpRequest();x.open("GET","/hold",false);x.send();});</script>`)
	mux := http.NewServeMux()
	mux.Handle("/", page)
	mux.HandleFunc("/hold", func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
		w.WriteHeader(http.StatusNoContent)
	})
	tools, sess, siteBase := browserRedactFixture(t, mux)
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)

	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": siteBase + "/"}).IsError)
	secretRef := refByName(t, tools, "SecretField")
	entry, ok := sess.lookupRef(secretRef)
	require.True(t, ok)
	border := borderBoxScreenshotRect(t, sess, entry.backendNodeID)
	require.False(t, border.Empty())

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	typeTool := toolBy(t, tools, "type")
	raw, err := json.Marshal(map[string]any{"ref": secretRef, "text": "{{login.site.test.username}}"})
	require.NoError(t, err)
	typeDone := make(chan agenttool.Result, 1)
	typeErr := make(chan error, 1)
	go func() {
		res, err := typeTool.Execute(ctx, raw, &agenttool.SessionContext{})
		typeErr <- err
		typeDone <- res
	}()

	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the credential insert never reached the page's input handler")
	}

	type capture struct {
		shot []byte
		err  error
	}
	captured := make(chan capture, 1)
	go func() {
		shot, err := sess.CaptureRedacted(ctx)
		captured <- capture{shot, err}
	}()
	// Let the capture start and queue behind the insert before releasing it.
	time.Sleep(200 * time.Millisecond)
	releaseFn()

	require.NoError(t, <-typeErr)
	res := <-typeDone
	require.False(t, res.IsError, "type: %s", res.Content)
	got := <-captured
	require.NoError(t, got.err, "the field is resolvable, so the capture must succeed")
	img, err := png.Decode(bytes.NewReader(got.shot))
	require.NoError(t, err)
	assert.Zero(t, redPixels(img, border), "the credential typed during the capture must be painted over")
}
