package browser

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/browser/judge"
)

// reviewPage has a form with a "Place order" submit button that counts
// clicks, a text field holding a value, and a control to rename the button.
func reviewPage(clicks *atomic.Int32) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><body>` +
			`<form action="/orders/new" onsubmit="event.preventDefault(); fetch('/hit');">` +
			`<input aria-label="Note" value="secret-typed-value">` +
			`<button id="go" type="submit">Place order</button></form>` +
			`</body></html>`))
	})
	mux.HandleFunc("/hit", func(w http.ResponseWriter, _ *http.Request) { clicks.Add(1) })
	return mux
}

func reviewTools(t *testing.T, clicks *atomic.Int32) ([]agenttool.Tool, *Session, string) {
	t.Helper()
	fx := startFixture(t, reviewPage(clicks))
	fx.rt.Spec.Interaction = "act"
	tools := fx.synthTools(t, false)
	sess := tools[0].(*browserTool).sess
	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": fx.siteBase + "/"}).IsError)
	return tools, sess, fx.siteBase
}

func runCall(t *testing.T, tl agenttool.Tool, callID string, args map[string]any) agenttool.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(agenttool.WithCallID(context.Background(), callID), 40*time.Second)
	defer cancel()
	res, err := tl.Execute(ctx, raw, &agenttool.SessionContext{})
	require.NoError(t, err)
	return res
}

func TestReviewFacts_DescribeTheTargetWithoutItsValue(t *testing.T) {
	var clicks atomic.Int32
	tools, _, _ := reviewTools(t, &clicks)
	click := toolBy(t, tools, "click").(ReviewableAction)
	ref := refByName(t, tools, "Place order")

	facts, acting, err := click.ReviewFacts(context.Background(), json.RawMessage(`{"ref":"`+ref+`"}`))
	require.NoError(t, err)
	require.True(t, acting)
	assert.Equal(t, "click", facts.Op)
	assert.Equal(t, "place order", facts.Text)
	assert.Equal(t, "/orders/new", facts.FormAction)
	assert.True(t, facts.Submits)
	assert.Equal(t, "site.test", facts.Host)

	typ := toolBy(t, tools, "type").(ReviewableAction)
	noteRef := refByName(t, tools, "Note")
	facts, acting, err = typ.ReviewFacts(context.Background(), json.RawMessage(`{"ref":"`+noteRef+`","text":"hello"}`))
	require.NoError(t, err)
	require.True(t, acting)
	assert.Equal(t, "hello", facts.Value, "the value the call will type is shown")
	raw, err := json.Marshal(facts)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "secret-typed-value", "what the field already holds is never read")

	read := toolBy(t, tools, "read").(ReviewableAction)
	_, acting, err = read.ReviewFacts(context.Background(), nil)
	require.NoError(t, err)
	assert.False(t, acting, "reading changes nothing and is not reviewed")
}

func TestReviewedAction_RefusedWhenThePageChangedAfterReview(t *testing.T) {
	var clicks atomic.Int32
	tools, sess, _ := reviewTools(t, &clicks)
	click := toolBy(t, tools, "click")
	rv := click.(ReviewableAction)
	rv.RequireReview()
	ref := refByName(t, tools, "Place order")

	t.Run("not reviewed: refused, nothing done", func(t *testing.T) {
		res := runCall(t, click, "call-unreviewed", map[string]any{"ref": ref})
		assert.True(t, res.IsError)
		assert.Contains(t, res.Content, "not reviewed")
		assert.Equal(t, int32(0), clicks.Load())
	})

	t.Run("the button changed after review: refused, nothing done", func(t *testing.T) {
		facts, _, err := rv.ReviewFacts(context.Background(), json.RawMessage(`{"ref":"`+ref+`"}`))
		require.NoError(t, err)
		rv.ExpectReviewed("call-1", facts)
		// The page swaps what the button does after it was reviewed.
		require.NoError(t, sess.do(context.Background(), shortTimeout, func(c context.Context) error {
			return evalJS(c, `document.getElementById('go').textContent='Delete account'`)
		}))
		res := runCall(t, click, "call-1", map[string]any{"ref": ref})
		assert.True(t, res.IsError)
		assert.Contains(t, res.Content, "page changed")
		time.Sleep(300 * time.Millisecond)
		assert.Equal(t, int32(0), clicks.Load(), "the click did not happen")
	})

	t.Run("unchanged page: the reviewed call runs once", func(t *testing.T) {
		require.NoError(t, sess.do(context.Background(), shortTimeout, func(c context.Context) error {
			return evalJS(c, `document.getElementById('go').textContent='Place order'`)
		}))
		ref := refByName(t, tools, "Place order")
		facts, _, err := rv.ReviewFacts(context.Background(), json.RawMessage(`{"ref":"`+ref+`"}`))
		require.NoError(t, err)
		rv.ExpectReviewed("call-2", facts)
		res := runCall(t, click, "call-2", map[string]any{"ref": ref})
		require.False(t, res.IsError, "%s", res.Content)
		require.Eventually(t, func() bool { return clicks.Load() == 1 }, 5*time.Second, 50*time.Millisecond)

		again := runCall(t, click, "call-2", map[string]any{"ref": refByName(t, tools, "Place order")})
		assert.True(t, again.IsError, "a review is good for its one call only")
		assert.Contains(t, again.Content, "not reviewed")
	})
}

func evalJS(c context.Context, js string) error {
	return runAction(c, func(ac context.Context) error {
		_, exc, err := runtimeEvaluate(js).Do(ac)
		if err != nil {
			return err
		}
		if exc != nil {
			return &jsError{strings.TrimSpace(exc.Text)}
		}
		return nil
	})
}

type jsError struct{ msg string }

func (e *jsError) Error() string { return "javascript: " + e.msg }

// factsPage holds the shapes whose facts once let a form-submitting or
// handler-running click read as benign.
func factsPage() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><body>` +
			`<form action="/search"><input aria-label="Query"><button type="submit">Search</button>` +
			`<a href="/account/delete?confirm=1">Yes, I'm sure</a></form>` +
			`<a href="#" onclick="return false">Archive item</a>` +
			`<form action="/checkout"><button type="submit"><p>Continue to payment</p></button></form>` +
			`<form action="/settings"><button role="link">Notifications tab</button></form>` +
			`<form action="/profile"><label for="dn">Display name</label><input id="dn">` +
			`<button type="button" onclick="void 0"><p>Preview card</p></button>` +
			`<button type="submit">Save</button></form>` +
			// Links a click on which can run a page handler, and one that cannot.
			`<div onclick="fetch('/hit',{method:'POST'})"><a href="/items">Details</a></div>` +
			`<a href="/items2" onclick="fetch('/hit',{method:'POST'});return false">Older items</a>` +
			`<a id="fw" href="/items3">Framework link</a>` +
			`<table><tr id="row" style="cursor:pointer"><td><a href="/items4">Row link</a></td></tr></table>` +
			`<a href="/items5" ping="/hit">Pinged link</a>` +
			`<a href="/items6">Plain details</a>` +
			// Labels whose control is a submit button.
			`<form action="/hit" method="post"><label for="lgo"><p>Continue</p></label>` +
			`<button id="lgo" type="submit" aria-label="Go"></button></form>` +
			`<form action="/hit" method="post"><label><p>Proceed</p><input type="submit" style="display:none"></label></form>` +
			// Buttons whose form is not the one around them, or none.
			`<form action="/profile/save"><button formaction="/elsewhere">Save elsewhere</button></form>` +
			`<form id="remote" action="/remote/save"></form><button form="remote">Remote save</button>` +
			`<button>Loose button</button>` +
			`<button><span>Loose text</span></button>` +
			// Inline handlers above a link across a shadow root, open and
			// closed: on the host, and around the slot the link is assigned to.
			`<my-card onclick="fetch('/hit',{method:'POST'})"><template shadowrootmode="open"><a href="/items7">Hosted open</a></template></my-card>` +
			`<my-card onclick="fetch('/hit',{method:'POST'})"><template shadowrootmode="closed"><a href="/items8">Hosted closed</a></template></my-card>` +
			`<my-card><template shadowrootmode="open"><div onclick="fetch('/hit',{method:'POST'})"><slot></slot></div></template><a href="/items9">Slotted open</a></my-card>` +
			`<my-card><template shadowrootmode="closed"><div onclick="fetch('/hit',{method:'POST'})"><slot></slot></div></template><a href="/items10">Slotted closed</a></my-card>` +
			// Text slotted into a shadow button that runs a handler.
			`<form action="/hit" method="post"><my-btn><template shadowrootmode="open"><button type="button" onclick="fetch('/hit',{method:'POST'})"><slot></slot></button></template><p>Shadow continue</p></my-btn><button type="submit">Shadow save</button></form>` +
			// A submit posts its form without a submitter.
			`<form action="/account/delete" method="post"><button formaction="/draft/save">Save draft</button><a href="/help">Help page</a></form>` +
			// A framework attaches its handler as a property and a listener, not
			// an attribute, the way React does.
			`<script>(function(){` +
			`var a=document.getElementById('fw');` +
			`a.__reactProps$abc={onClick:function(){fetch('/hit',{method:'POST'})}};` +
			`a.addEventListener('click',function(e){e.preventDefault();fetch('/hit',{method:'POST'})});` +
			`document.getElementById('row').addEventListener('click',function(){fetch('/hit',{method:'POST'})});` +
			`})()</script>` +
			`</body></html>`))
	})
	return mux
}

// refByRoleAndName returns the first ref the read outline lists with exactly
// that role and accessible name.
func refByRoleAndName(t *testing.T, tools []agenttool.Tool, role, name string) string {
	t.Helper()
	res := run(t, toolBy(t, tools, "read"), map[string]any{})
	require.False(t, res.IsError, "%s", res.Content)
	want := role + " " + strconv.Quote(name)
	for _, line := range strings.Split(res.Content, "\n") {
		line = strings.TrimSpace(line)
		end := strings.IndexByte(line, ']')
		if !strings.HasPrefix(line, "[e") || end < 0 {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line[end+1:]), want) {
			return line[1:end]
		}
	}
	t.Fatalf("no %s line in:\n%s", want, res.Content)
	return ""
}

func TestReviewFacts_ReportWhatAClickActuallyReaches(t *testing.T) {
	fx := startFixture(t, factsPage())
	fx.rt.Spec.Interaction = "act"
	tools := fx.synthTools(t, false)
	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": fx.siteBase + "/"}).IsError)
	click := toolBy(t, tools, "click").(ReviewableAction)
	factsOf := func(t *testing.T, role, name string) ActionFacts {
		t.Helper()
		ref := refByRoleAndName(t, tools, role, name)
		facts, acting, err := click.ReviewFacts(context.Background(), json.RawMessage(`{"ref":"`+ref+`"}`))
		require.NoError(t, err)
		require.True(t, acting)
		return facts
	}

	t.Run("a link inside a form reports the link's own href, not the form action", func(t *testing.T) {
		f := factsOf(t, "link", "Yes, I'm sure")
		assert.Equal(t, "/account/delete", f.FormAction)
		assert.False(t, f.Submits)
	})
	t.Run("a same-page link reports no destination", func(t *testing.T) {
		f := factsOf(t, "link", "Archive item")
		assert.Empty(t, f.FormAction)
	})
	t.Run("text inside a submit button reports Submits", func(t *testing.T) {
		f := factsOf(t, "text", "Continue to payment")
		assert.True(t, f.Submits)
		assert.True(t, f.InsideControl)
	})
	t.Run("a link-role button inside a form reports Submits", func(t *testing.T) {
		f := factsOf(t, "link", "Notifications tab")
		assert.True(t, f.Submits)
	})
	t.Run("text inside a non-submit button reports InsideControl", func(t *testing.T) {
		f := factsOf(t, "text", "Preview card")
		assert.False(t, f.Submits)
		assert.True(t, f.InsideControl)
	})
	t.Run("a field's label text is inert caption text in a submit-bearing form", func(t *testing.T) {
		f := factsOf(t, "text", "Display name")
		assert.False(t, f.Submits)
		assert.False(t, f.InsideControl)
		assert.True(t, f.FormHasSubmit)
	})

	// A link is only cleared as navigation when it is provably plain: these
	// cover the shapes whose click can run a page handler instead.
	deterministic := judge.NewDeterministic()
	tierOf := func(t *testing.T, f ActionFacts) judge.Tier {
		t.Helper()
		v, err := deterministic.Classify(context.Background(), judge.Action{
			Op: f.Op, Role: f.Role, Text: f.Text, FormAction: f.FormAction, Container: f.Container,
			Host: f.Host, PageURL: f.PageURL, Submits: f.Submits, FormHasSubmit: f.FormHasSubmit,
			InsideControl: f.InsideControl, PlainLink: f.PlainLink,
		}, judge.PageContext{})
		require.NoError(t, err)
		return v.Tier
	}
	t.Run("a link inside an element with a click handler is not plain and goes to review", func(t *testing.T) {
		f := factsOf(t, "link", "Details")
		assert.Equal(t, "/items", f.FormAction)
		assert.True(t, f.InsideControl)
		assert.False(t, f.PlainLink)
		assert.Equal(t, judge.TierMutate, tierOf(t, f))
	})
	t.Run("a link with its own inline handler is not plain and goes to review", func(t *testing.T) {
		f := factsOf(t, "link", "Older items")
		assert.False(t, f.PlainLink)
		assert.Equal(t, judge.TierMutate, tierOf(t, f))
	})
	t.Run("a framework-style link is not plain and goes to review", func(t *testing.T) {
		f := factsOf(t, "link", "Framework link")
		assert.False(t, f.PlainLink)
		assert.Equal(t, judge.TierMutate, tierOf(t, f))
	})
	t.Run("a link in a clickable row is not plain and goes to review", func(t *testing.T) {
		f := factsOf(t, "link", "Row link")
		assert.False(t, f.PlainLink)
		assert.Equal(t, judge.TierMutate, tierOf(t, f))
	})
	t.Run("a link that pings is not plain and goes to review", func(t *testing.T) {
		f := factsOf(t, "link", "Pinged link")
		assert.False(t, f.PlainLink)
		assert.Equal(t, judge.TierMutate, tierOf(t, f))
	})
	t.Run("a plain link is still cleared as navigation", func(t *testing.T) {
		f := factsOf(t, "link", "Plain details")
		assert.Equal(t, "/items6", f.FormAction)
		assert.True(t, f.PlainLink)
		assert.Equal(t, judge.TierNavigate, tierOf(t, f))
	})

	t.Run("text in a label for a submit button reports Submits", func(t *testing.T) {
		f := factsOf(t, "text", "Continue")
		assert.True(t, f.Submits)
		assert.True(t, f.InsideControl)
		assert.Equal(t, judge.TierMutate, tierOf(t, f))
	})
	t.Run("text in a label wrapping a submit input reports Submits", func(t *testing.T) {
		f := factsOf(t, "text", "Proceed")
		assert.True(t, f.Submits)
		assert.Equal(t, judge.TierMutate, tierOf(t, f))
	})

	t.Run("a button's formaction is its destination, not its form's action", func(t *testing.T) {
		f := factsOf(t, "button", "Save elsewhere")
		assert.True(t, f.Submits)
		assert.Equal(t, "/elsewhere", f.FormAction)
	})
	t.Run("a button owned by a form elsewhere reports that form", func(t *testing.T) {
		f := factsOf(t, "button", "Remote save")
		assert.True(t, f.Submits)
		assert.Equal(t, "/remote/save", f.FormAction)
		assert.True(t, f.FormHasSubmit)
	})
	t.Run("a button outside any form does not submit", func(t *testing.T) {
		f := factsOf(t, "button", "Loose button")
		assert.False(t, f.Submits)
		assert.Empty(t, f.FormAction)
	})
	t.Run("text in a button outside any form does not submit", func(t *testing.T) {
		f := factsOf(t, "text", "Loose text")
		assert.False(t, f.Submits)
		assert.True(t, f.InsideControl)
	})

	for _, name := range []string{"Hosted open", "Hosted closed", "Slotted open", "Slotted closed"} {
		t.Run("a link under an inline handler across a shadow root ("+name+") is not plain and goes to review", func(t *testing.T) {
			f := factsOf(t, "link", name)
			assert.False(t, f.PlainLink)
			assert.Equal(t, judge.TierMutate, tierOf(t, f))
		})
	}
	t.Run("text slotted into a shadow button reports InsideControl", func(t *testing.T) {
		f := factsOf(t, "text", "Shadow continue")
		assert.True(t, f.InsideControl)
		assert.NotEqual(t, judge.TierNavigate, tierOf(t, f))
	})
	t.Run("a click on a button with formaction still reports the formaction", func(t *testing.T) {
		f := factsOf(t, "button", "Save draft")
		assert.Equal(t, "/draft/save", f.FormAction)
	})

	submit := toolBy(t, tools, "submit").(ReviewableAction)
	for _, tc := range []struct{ role, name string }{{"button", "Save draft"}, {"link", "Help page"}} {
		t.Run("submit on a "+tc.role+" in a form reports the form's own action", func(t *testing.T) {
			ref := refByRoleAndName(t, tools, tc.role, tc.name)
			f, acting, err := submit.ReviewFacts(context.Background(), json.RawMessage(`{"ref":"`+ref+`"}`))
			require.NoError(t, err)
			require.True(t, acting)
			assert.Equal(t, "/account/delete", f.FormAction, "requestSubmit() with no submitter posts to the form's action")
		})
	}
}
