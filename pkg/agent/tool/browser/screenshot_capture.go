package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"math"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
)

// BrowserScreenshotCapturer captures a redacted viewport screenshot of the
// current page. Injected into the runner's interaction-publish paths; the
// browser session is the only implementation.
type BrowserScreenshotCapturer interface {
	CaptureRedacted(ctx context.Context) ([]byte, error)
}

// ScreenshotProvider is implemented by a tool whose live browser session can
// produce a redacted approval screenshot. The runner's approval-publish path
// (pkg/agent/runner) type-asserts a dispatched tool.Tool for this interface —
// the same optional-interface idiom NamedCallArgs uses (tools.go) to surface
// CurrentHost to the Permission check — rather than threading a capturer
// through a new Loop-level seam. Only *browserTool implements it; a
// non-browser tool therefore never yields a capturer and the runner never
// captures a screenshot for it.
type ScreenshotProvider interface {
	// ScreenshotCapturer returns the capturer for this tool's live session, or
	// nil if none is available (e.g. a browserTool synthesized without a
	// session in a unit test).
	ScreenshotCapturer() BrowserScreenshotCapturer
}

// CaptureRedacted captures the viewport and paints over every field a secret
// was typed into while the current document was loaded. It is FAIL-CLOSED: if
// the document cannot be identified, or any such field's box cannot be
// resolved, it returns an error and NO bytes, so the caller ships no
// screenshot rather than one that might reveal a typed secret. A lost browser
// connection is an error too (doPage): the reconnect opened a blank tab, which
// is not the page the request is about.
//
// The fields come from Session.filledByDoc, not the blanked set: navigate,
// follow and back clear the blanked set, but a fragment or history navigation
// keeps the document (and the typed value) on screen, and a back-forward cache
// restore brings it back.
//
// It is safe beside a concurrent credential type on the same session: see the
// read below.
func (s *Session) CaptureRedacted(ctx context.Context) ([]byte, error) {
	var shot []byte
	var boxes []image.Rectangle
	runErr := s.doPage(ctx, snapshotTimeout, func(c context.Context) error {
		// Read the filled fields INSIDE the critical section. A type or code
		// op records its field inside its own do() closure, before inserting,
		// serialized with this one by the session semaphore, so reading here
		// cannot miss a field a just-completed type put a secret in. Read
		// before the semaphore, a concurrent type could land a credential
		// whose field was not yet recorded, and the image would show it.
		loader, err := mainFrameLoaderID(c)
		if err != nil {
			return fmt.Errorf("redact: %w", err)
		}
		blanked := s.filledNodesIn(loader)
		// Device pixel ratio: CaptureScreenshot pixels are DPR * CSS pixels,
		// while GetBoxModel returns CSS pixels, so boxes must be scaled.
		var dpr float64 = 1
		if ae := runAction(c, func(ac context.Context) error {
			r, _, err := runtime.Evaluate("window.devicePixelRatio").Do(ac)
			if err != nil {
				// Fail closed: without a trusted DPR we could compute boxes at 1x
				// against a 2x screenshot and UNDER-cover the field on a HiDPI
				// display. An eval error must ship no screenshot, like a box
				// resolution failure — not silently assume 1x.
				return fmt.Errorf("redact: read device pixel ratio: %w", err)
			}
			if r != nil && r.Value != nil {
				_ = json.Unmarshal(r.Value, &dpr) // best-effort; a weird value falls back below
			}
			if dpr <= 0 {
				dpr = 1
			}
			return nil
		}); ae != nil {
			return ae
		}
		before, err := resolveRedactionBoxes(c, blanked, dpr)
		if err != nil {
			return err
		}
		boxes = before
		if ae := runAction(c, func(ac context.Context) error {
			var e error
			shot, e = page.CaptureScreenshot().Do(ac)
			return e
		}); ae != nil {
			return ae
		}
		// The page can reflow between resolving the boxes and taking the
		// picture (a script, an animation), moving a field out from under its
		// box. Resolve them again and fail closed if any moved. Both reads use
		// the same coordinates as the capture: DOM.getBoxModel quads are
		// relative to the viewport, which is what CaptureScreenshot shows
		// (TestCaptureRedacted_ScrolledPage pins this on a scrolled page).
		after, err := resolveRedactionBoxes(c, blanked, dpr)
		if err != nil {
			return err
		}
		if !sameRects(before, after) {
			return fmt.Errorf("redact: a credential field moved during the capture")
		}
		// A page script can also swap the document during the capture (a
		// history.back() into the back-forward cache restores one with its
		// typed values). Fail closed if the document changed.
		now, err := mainFrameLoaderID(c)
		if err != nil {
			return fmt.Errorf("redact: %w", err)
		}
		if now != loader {
			return fmt.Errorf("redact: the page changed documents during the capture")
		}
		return nil
	})
	if runErr != nil {
		return nil, runErr
	}
	return redactPNG(shot, boxes)
}

// boxFromModelScaled converts a CDP box model to an axis-aligned rectangle in
// screenshot pixels covering the element's BORDER quad
// [x1,y1,x2,y2,x3,y3,x4,y4]: we take its bounding rect and scale by the device
// pixel ratio. The border quad, not the content quad: a text control clips its
// inner editor to the padding box, so a large font in a short field draws the
// typed glyphs into the padding band, outside the content box.
func boxFromModelScaled(b *dom.BoxModel, dpr float64) image.Rectangle {
	if b == nil || len(b.Border) < 8 {
		return image.Rectangle{}
	}
	q := b.Border
	xs := []float64{q[0], q[2], q[4], q[6]}
	ys := []float64{q[1], q[3], q[5], q[7]}
	minX, maxX, minY, maxY := xs[0], xs[0], ys[0], ys[0]
	for _, x := range xs {
		if x < minX {
			minX = x
		}
		if x > maxX {
			maxX = x
		}
	}
	for _, y := range ys {
		if y < minY {
			minY = y
		}
		if y > maxY {
			maxY = y
		}
	}
	// Floor the min corners and ceil the max corners so the rect FULLY ENCLOSES
	// the field after DPR scaling — a fractional scaled edge (e.g. 560.4px) must
	// never leave a sub-pixel sliver of the credential field unpainted.
	return image.Rect(
		int(math.Floor(minX*dpr)), int(math.Floor(minY*dpr)),
		int(math.Ceil(maxX*dpr)), int(math.Ceil(maxY*dpr)),
	)
}

// resolveRedactionBoxes resolves each blanked field's box in screenshot pixels.
// Any field that cannot be placed fails the capture closed.
func resolveRedactionBoxes(c context.Context, blanked []int64, dpr float64) ([]image.Rectangle, error) {
	out := make([]image.Rectangle, 0, len(blanked))
	for _, id := range blanked {
		var box *dom.BoxModel
		if ae := runAction(c, func(ac context.Context) error {
			var e error
			box, e = dom.GetBoxModel().WithBackendNodeID(cdp.BackendNodeID(id)).Do(ac)
			return e
		}); ae != nil {
			// Fail closed: a blanked field we can't locate means we can't
			// prove the screenshot is clean.
			return nil, fmt.Errorf("redact: box for blanked node %d: %w", id, ae)
		}
		// An empty rect (a non-nil box with too few quad points) is also a
		// resolution failure: we cannot prove what region holds the secret,
		// so fail closed rather than ship an unredacted field.
		if r := boxFromModelScaled(box, dpr); r.Empty() {
			return nil, fmt.Errorf("redact: empty box for blanked node %d", id)
		} else {
			out = append(out, r)
		}
	}
	return out, nil
}

func sameRects(a, b []image.Rectangle) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
