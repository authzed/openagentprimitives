package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/chromedp/cdproto/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// scrolledSecretPage puts a solid-red text field far below the first screen,
// so it is visible only after the page scrolls.
func scrolledSecretPage() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><head><style>` +
			`html,body{margin:0;padding:0;background:#ffffff;}` +
			`#spacer{height:1800px;}` +
			`#secret{display:block;margin-left:40px;width:240px;height:60px;` +
			`padding:0;background:#ff0000;color:#ff0000;border:0;outline:0;font-size:24px;}` +
			`#after{height:1800px;}` +
			`</style></head><body><div id="spacer"></div>` +
			`<form><input id="secret" type="text" aria-label="SecretField"></form>` +
			`<div id="after"></div></body></html>`))
	})
}

// onScreenRect is the field's position in the captured image, measured the
// way the screen shows it — getBoundingClientRect, which is relative to the
// viewport — scaled by the device pixel ratio. Independent of how
// CaptureRedacted places its boxes.
func onScreenRect(t *testing.T, sess *Session) image.Rectangle {
	t.Helper()
	var out struct{ X, Y, W, H, DPR float64 }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, sess.do(ctx, shortTimeout, func(c context.Context) error {
		return runAction(c, func(ac context.Context) error {
			r, _, err := runtime.Evaluate(`JSON.stringify((function(){var b=document.getElementById('secret').getBoundingClientRect();` +
				`return {X:b.left,Y:b.top,W:b.width,H:b.height,DPR:window.devicePixelRatio};})())`).Do(ac)
			if err != nil {
				return err
			}
			var s string
			if err := json.Unmarshal(r.Value, &s); err != nil {
				return err
			}
			return json.Unmarshal([]byte(s), &out)
		})
	}))
	return image.Rect(int(math.Ceil(out.X*out.DPR)), int(math.Ceil(out.Y*out.DPR)),
		int(math.Floor((out.X+out.W)*out.DPR)), int(math.Floor((out.Y+out.H)*out.DPR)))
}

// TestCaptureRedacted_ScrolledPage: on a page scrolled so the credential field
// is shown well below where it sits in the document's first screen, the black
// box must land where the field is on screen.
func TestCaptureRedacted_ScrolledPage(t *testing.T) {
	fx := startFixture(t, scrolledSecretPage())
	fx.rt.Spec.Interaction = "act"
	fx.rt.IdentityName = "site-identity"
	fx.rt.Catalog = []spiceboxv1alpha1.BrowserLoginRef{{
		ID: "login-site", Label: "Site", Hosts: []spiceboxv1alpha1.BrowserLoginHost{{Host: "site.test"}},
	}}
	ff := &fakeFetcher{}
	tools, err := Synthesize(fx.rt, fx.gateURL, chromeToken, false, ff.fetch(), nil, nil, false)
	require.NoError(t, err)
	sess := tools[0].(*browserTool).sess
	t.Cleanup(func() { sess.Close() })
	var _ []agenttool.Tool = tools

	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": fx.siteBase + "/"}).IsError)
	ref := refByName(t, tools, "SecretField")
	typed := run(t, toolBy(t, tools, "type"), map[string]any{"ref": ref, "text": "{{login.site.test.username}}"})
	require.False(t, typed.IsError, typed.Content)

	// Scroll so the field is on screen, partway down the viewport.
	require.NoError(t, sess.do(context.Background(), shortTimeout, func(c context.Context) error {
		return runAction(c, func(ac context.Context) error {
			_, _, err := runtime.Evaluate(`window.scrollTo(0, 1700)`).Do(ac)
			return err
		})
	}))
	rect := onScreenRect(t, sess)
	require.Greater(t, rect.Min.Y, 0, "the field is on screen after the scroll")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shot, err := sess.CaptureRedacted(ctx)
	require.NoError(t, err)
	img, err := png.Decode(bytes.NewReader(shot))
	require.NoError(t, err)
	require.True(t, rect.In(img.Bounds()), "the field's on-screen rect %v is inside the image %v", rect, img.Bounds())
	for _, p := range samplePoints(rect) {
		r, g, b, _ := img.At(p.X, p.Y).RGBA()
		assert.True(t, r == 0 && g == 0 && b == 0, "on-screen field pixel (%d,%d) must be black, got r=%d g=%d b=%d", p.X, p.Y, r>>8, g>>8, b>>8)
	}
	// Control: the page above the field is untouched white, so the box was
	// placed on the field, not over the whole image.
	cr, cg, cb, _ := img.At(2, 2).RGBA()
	assert.True(t, cr == 0xffff && cg == 0xffff && cb == 0xffff, "background outside the field must be untouched")
}

// TestCaptureRedacted_FieldMovingDuringCaptureShipsNothing: a field that moves
// while the screenshot is taken could slide out from under its black box, so
// the capture must not be stored at all.
func TestCaptureRedacted_FieldMovingDuringCaptureShipsNothing(t *testing.T) {
	fx := startFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><head><style>` +
			`html,body{margin:0;padding:0;background:#ffffff;}` +
			`#secret{position:absolute;left:40px;top:40px;width:240px;height:60px;background:#ff0000;color:#ff0000;border:0;}` +
			`</style></head><body><form><input id="secret" type="text" aria-label="SecretField"></form>` +
			`<script>var y=40;setInterval(function(){y=(y+7)%400;document.getElementById('secret').style.top=y+'px';},1);</script>` +
			`</body></html>`))
	}))
	fx.rt.Spec.Interaction = "act"
	fx.rt.IdentityName = "site-identity"
	fx.rt.Catalog = []spiceboxv1alpha1.BrowserLoginRef{{
		ID: "login-site", Label: "Site", Hosts: []spiceboxv1alpha1.BrowserLoginHost{{Host: "site.test"}},
	}}
	ff := &fakeFetcher{}
	tools, err := Synthesize(fx.rt, fx.gateURL, chromeToken, false, ff.fetch(), nil, nil, false)
	require.NoError(t, err)
	sess := tools[0].(*browserTool).sess
	t.Cleanup(func() { sess.Close() })

	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": fx.siteBase + "/"}).IsError)
	ref := refByName(t, tools, "SecretField")
	require.False(t, run(t, toolBy(t, tools, "type"), map[string]any{"ref": ref, "text": "{{login.site.test.username}}"}).IsError)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shot, err := sess.CaptureRedacted(ctx)
	assert.Error(t, err, "a field that moved during the capture must fail closed")
	assert.Zero(t, len(shot), "no bytes")
}
