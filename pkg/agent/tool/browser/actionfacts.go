package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/authzed/openagentprimitives/pkg/tools/browserpolicy"
)

// ActionFacts describes the page element one acting call (click, type, press,
// select, submit) would act on, as the page shows it at that moment. They are
// what an action reviewer judges, and what the tool re-reads under the session
// lock just before acting: if they no longer match what was judged, the page
// changed in between and the action is not taken.
//
// A field's typed value is never read: Text comes from the element's label or
// visible text only, and is empty for a field that holds a credential.
type ActionFacts struct {
	Op            string `json:"op"`            // click | type | press | select | submit
	Role          string `json:"role"`          // the target's accessibility role
	Text          string `json:"text"`          // the target's accessible name or visible text, normalized
	FormAction    string `json:"formAction"`    // URL path of where the action goes: for submit, the action of the form the submit tool submits (it sends no submitter, so a button's formaction does not apply); else the target's link href, else the formaction or form action its click submits; "" for a same-page link
	Container     string `json:"container"`     // a stable id for the nearest ancestor container
	Host          string `json:"host"`          // the page's canonical host
	PageURL       string `json:"pageURL"`       // the page's URL
	Submits       bool   `json:"submits"`       // a click on the target activates a submit control that has a form
	FormHasSubmit bool   `json:"formHasSubmit"` // the target's form has a submit control
	InsideControl bool   `json:"insideControl"` // the target sits inside another clickable control (button, link, handler), or in a label for a button, or inside a custom element (whose shadow tree may hold one), across shadow roots and slots
	// PlainLink is true only when the target's link is proved to be a plain
	// navigation: an http(s) href that is not a same-page link and sends no
	// ping, with no inline on* handler and no framework marker the script can
	// see on the link or any ancestor up to the document, and no clickable
	// container (a button or link role, a row, a pointer cursor) around it.
	// Ancestors are walked through the composed tree (a slotted node's slot, a
	// shadow root's host), and any custom element on the way fails the proof,
	// since a closed shadow root hides its slots. It cannot see a listener
	// added with addEventListener by code that leaves no marker, nor a closed
	// shadow root attached to a built-in element, which is why everything short
	// of this proof is false.
	PlainLink bool   `json:"plainLink"`
	Key       string `json:"key,omitempty"` // the key a press sends
	// Value is what the action will put on the page (the text a type enters,
	// credential placeholders unexpanded; the option a select picks). It comes
	// from the call's arguments, not the page, so it is not part of the
	// comparison: the arguments of one call do not change.
	Value string `json:"value,omitempty"`
}

// SameTarget reports whether f and o describe the same action on the same
// element of the same page.
func (f ActionFacts) SameTarget(o ActionFacts) bool {
	f.Value, o.Value = "", ""
	return f == o
}

// errNoSuchRef reports a ref that names nothing on the current page.
var errNoSuchRef = errors.New("that ref is not on the current page; read the page again")

type actionFactsRaw struct {
	FormAction    string `json:"formAction"`
	SubmitAction  string `json:"submitAction"`
	Container     string `json:"container"`
	Text          string `json:"text"`
	Submits       bool   `json:"submits"`
	FormHasSubmit bool   `json:"formHasSubmit"`
	InsideControl bool   `json:"insideControl"`
	PlainLink     bool   `json:"plainLink"`
	Role          string `json:"role"`
}

// actionFactsScript runs with `this` bound to the target element. It walks
// only structure and labels; it never reads a field's value.
const actionFactsScript = `function() {
  // composedParent is n's parent in the composed (rendered) tree: the slot a
  // node is assigned to, else its parent element, else the host of the shadow
  // root it sits at the top of. parentElement and closest() stop at a shadow
  // root and ignore slots, so a handler on a host or on a slot's ancestors in
  // a shadow tree would otherwise go unseen.
  function composedParent(n) {
    if (!n) { return null; }
    if (n.assignedSlot) { return n.assignedSlot; }
    if (n.parentElement) { return n.parentElement; }
    var root = n.getRootNode ? n.getRootNode() : null;
    return (root && root.host) ? root.host : null;
  }
  // composedClosest is closest() over the composed tree, from n itself.
  function composedClosest(n, selector) {
    for (; n; n = composedParent(n)) {
      if (n.nodeType === 1 && n.matches(selector)) { return n; }
    }
    return null;
  }
  // isCustomElement reports a custom element: its shadow tree, if closed,
  // can hold a control or a slot the composed walk cannot see.
  function isCustomElement(n) {
    return !!(n && n.nodeType === 1 && n.localName && n.localName.indexOf("-") >= 0);
  }
  function hasCustomAncestor(n) {
    for (n = composedParent(n); n; n = composedParent(n)) {
      if (isCustomElement(n)) { return true; }
    }
    return false;
  }
  function isStableClass(c) {
    if (!c) { return false; }
    if (/^(css-|sc-)/.test(c)) { return false; }
    if (c.length > 12 && /^[a-zA-Z0-9_-]+$/.test(c) && /[0-9]/.test(c)) { return false; }
    return true;
  }
  function isSubmitControl(el) {
    if (!el || el.nodeType !== 1) { return false; }
    var tag = el.tagName;
    if (tag !== "BUTTON" && tag !== "INPUT") { return false; }
    var t = (el.type || "").toLowerCase();
    return t === "submit" || t === "image";
  }
  function formContainsSubmit(f) {
    if (!f || !f.elements) { return false; }
    for (var i = 0; i < f.elements.length; i++) {
      if (isSubmitControl(f.elements[i])) { return true; }
    }
    return false;
  }
  function containerOf(start) {
    var n = start;
    while (n && n.nodeType === 1) {
      if (n.id) { return n.id; }
      if (n.classList) {
        for (var i = 0; i < n.classList.length; i++) {
          if (isStableClass(n.classList[i])) { return n.classList[i]; }
        }
      }
      n = n.parentElement;
    }
    return (start && start.tagName) ? start.tagName.toLowerCase() : "";
  }
  function text(el) {
    if (!el) { return ""; }
    var label = el.getAttribute ? el.getAttribute("aria-label") : "";
    if (label && label.trim()) { return label.trim(); }
    if (typeof el.innerText === "string" && el.innerText.trim()) { return el.innerText.trim(); }
    if (typeof el.textContent === "string" && el.textContent.trim()) { return el.textContent.trim(); }
    // NEVER fall through to el.value: a form control's CURRENT value is the
    // user-/agent-entered content, not an accessible NAME, and for a filled
    // field it is a plaintext credential. ActionFacts.Text flows onto the
    // approval card, into the judge prompt, and into the web_action object id,
    // so reading el.value here would leak the typed secret through all three.
    // An input with no label/innerText/textContent simply has no accessible
    // name, which is the honest answer. (actionFacts also blanks Text outright
    // when the node is in the session's blanked set, for contenteditable and
    // any other value vector this per-property walk does not cover.)
    return "";
  }
  // isSamePage reports a link whose click stays on this document: a bare
  // fragment, a javascript: URL, or the current URL again. Such a link only
  // runs whatever click handler the page attached, so it has no destination
  // worth reporting and must not read as navigation.
  function isSamePage(link) {
    // An SVG <a> has no string href to follow; treat it as having no
    // destination rather than guess.
    if (typeof link.href !== "string") { return true; }
    var attr = (link.getAttribute("href") || "").trim().toLowerCase();
    if (attr === "" || attr.charAt(0) === "#" || attr.indexOf("javascript:") === 0) { return true; }
    return link.href.split("#")[0] === document.location.href.split("#")[0];
  }
  function isButtonControl(c) {
    if (!c || c.nodeType !== 1) { return false; }
    if (c.tagName === "BUTTON") { return true; }
    if (c.tagName !== "INPUT") { return false; }
    var t = (c.type || "").toLowerCase();
    return t === "submit" || t === "image" || t === "button" || t === "reset";
  }
  function formOf(n) {
    var f = n ? n.form : null;
    return (f && f.nodeType === 1 && f.tagName === "FORM") ? f : null;
  }
  // hasInlineHandler reports an on* attribute (onclick, onmousedown, ...), or
  // a pointer/click handler assigned as a property, on n.
  var handlerProps = ["onclick", "onauxclick", "onmousedown", "onmouseup", "onpointerdown", "onpointerup", "ontouchstart", "ontouchend", "onkeydown", "onkeyup"];
  function hasInlineHandler(n) {
    var attrs = n.attributes || [];
    for (var i = 0; i < attrs.length; i++) {
      if (attrs[i].name.toLowerCase().indexOf("on") === 0) { return true; }
    }
    for (var j = 0; j < handlerProps.length; j++) {
      if (typeof n[handlerProps[j]] === "function") { return true; }
    }
    return false;
  }
  // hasFrameworkMarker reports a sign that a framework or library may handle
  // clicks on n: its attribute syntax (Angular, Vue, Alpine, htmx, Turbo,
  // rails-ujs, Stimulus, Livewire, Phoenix) or the expando properties it
  // leaves on DOM nodes (React, Vue, Svelte, Angular's zone listeners, jQuery).
  var markerAttr = /^(ng-|data-ng-|_ngcontent|_nghost|v-on:|v-bind|data-v-|x-on:|x-data|@|hx-|data-hx-|data-turbo|data-method|data-remote|data-confirm|data-action|data-controller|wire:|phx-|data-phx|data-href|data-url|data-link)/;
  var markerProp = /^(__react|_react|__vue|_vei|__svelte|__ngContext__|__zone_symbol__|jQuery[0-9]|__preact|__ember|__x$|_x_|__click$|__htmx)/;
  function hasFrameworkMarker(n) {
    var attrs = n.attributes || [];
    for (var i = 0; i < attrs.length; i++) {
      if (markerAttr.test(attrs[i].name.toLowerCase())) { return true; }
    }
    var keys = Object.getOwnPropertyNames(n);
    for (var j = 0; j < keys.length; j++) {
      if (markerProp.test(keys[j])) { return true; }
    }
    var jq = window.jQuery;
    if (jq && typeof jq._data === "function") {
      try { if (jq._data(n, "events")) { return true; } } catch (e) { return true; }
    }
    return false;
  }
  // pageHasFramework reports a page-wide sign of a framework that routes or
  // delegates clicks from the document.
  function pageHasFramework() {
    var globals = ["__NEXT_DATA__", "__NUXT__", "__remixContext", "Turbo", "Turbolinks", "htmx", "Alpine", "Livewire", "Ember", "Backbone", "angular", "ng", "Vue", "React", "Stimulus", "liveSocket", "Rails", "$nuxt"];
    for (var i = 0; i < globals.length; i++) {
      if (window[globals[i]]) { return true; }
    }
    if (document.querySelector("[ng-version], [ng-app], [data-ng-app], [data-reactroot], [data-v-app], [data-server-rendered], [data-turbo], [data-sveltekit-preload-data], #__next, #___gatsby")) { return true; }
    return hasFrameworkMarker(document) || hasInlineHandler(document) || hasInlineHandler(window);
  }
  // plainLink is the proof isNavigationalLink in the deterministic judge
  // requires before clearing a link click: a click on the link can only
  // follow its href. It fails closed: anything it cannot rule out is false.
  function plainLink(link) {
    if (!link || isSamePage(link)) { return false; }
    var proto = (link.protocol || "").toLowerCase();
    if (proto !== "http:" && proto !== "https:") { return false; }
    if (link.hasAttribute("ping")) { return false; }
    for (var n = link; n; n = composedParent(n)) {
      if (n.nodeType !== 1) { continue; }
      if (isCustomElement(n) || hasInlineHandler(n) || hasFrameworkMarker(n)) { return false; }
    }
    var up = composedParent(link);
    if (up) {
      if (composedClosest(up, "button, a[href], label, summary, tr[tabindex], [role=button], [role=link], [role=row], [role=gridcell], [role=menuitem], [role=option], [role=tab], [role=treeitem]")) { return false; }
      // A pointer cursor on anything around the link is how a clickable row
      // or card shows itself when its handler was added in script.
      if (window.getComputedStyle(up).cursor === "pointer") { return false; }
    }
    return !pageHasFramework();
  }
  // A ref can name a bare text node (the read tools mint one for StaticText),
  // which has no closest(); structure is read from its parent element then.
  var el = this.nodeType === 1 ? this : this.parentElement;
  var outer = composedParent(this);
  var link = composedClosest(outer && this.nodeType !== 1 ? outer : el, "a[href]");
  // The control a click reaches: the target itself when it is a submit
  // control, else the button or input it sits in. Clicking inside a label
  // activates the label's control, so a label for a submit button submits.
  var nearestControl = outer ? composedClosest(outer, "button, input") : null;
  var label = el ? el.closest("label") : null;
  var labelled = label ? label.control : null;
  var control = isSubmitControl(this) ? this : nearestControl;
  if (!isSubmitControl(control) && isSubmitControl(labelled)) { control = labelled; }
  // The form a submit posts is the control's form owner (which honors the
  // form= attribute), not the nearest <form> around it. A submit control
  // with no form owner submits nothing.
  var owner = formOf(control);
  var submits = isSubmitControl(control) && !!owner;
  var form = owner || formOf(el) || (el ? el.closest("form") : null);
  // A click on (or inside) a link follows the link, not the enclosing form,
  // so the link's own href is read first. Else a submit reports where it
  // posts: its own formaction, else its form's action.
  var formAction = "";
  if (link && link.href) {
    if (!isSamePage(link)) { formAction = link.href; }
  } else if (submits && control.hasAttribute("formaction")) {
    formAction = control.formAction;
  } else if (form && form.getAttribute("action")) {
    formAction = form.action;
  }
  // insideControl reports that the target sits inside another interactive
  // element a click on it would also activate: a button, a link, or an
  // element with an inline click handler or a button/link role. A label
  // whose control is a button counts too: clicking anywhere in the label
  // activates the button and runs its handler. (A label for a field only
  // focuses the field.)
  // The walk is over the composed tree, and any custom element around the
  // target counts: a closed shadow root can hold a button around a slot that
  // no walk from outside can reach.
  var insideControl = !!(outer && composedClosest(outer, "button, a[href], input, select, summary, [onclick], [role=button], [role=link], [role=menuitem], [role=tab], [role=option]")) ||
    (labelled !== this && isButtonControl(labelled)) || hasCustomAncestor(this);
  // The form the submit tool submits, found the way it finds it. It calls
  // requestSubmit() with no submitter, so the form posts to its own action
  // whatever button the ref names.
  var submitForm = this.form || (this.closest ? this.closest("form") : null);
  var submitAction = (submitForm && submitForm.getAttribute && submitForm.getAttribute("action")) ? submitForm.action : "";
  var container = containerOf(this.parentElement);
  return {
    formAction: formAction,
    submitAction: submitAction,
    container: container,
    text: text(this),
    submits: submits,
    insideControl: insideControl,
    plainLink: plainLink(link),
    formHasSubmit: formContainsSubmit(form),
    role: (this.getAttribute && this.getAttribute("role")) || (this.tagName ? this.tagName.toLowerCase() : "")
  };
}`

// focusedElementScript returns the focused element, which a press acts on.
const focusedElementScript = `document.activeElement`

// ActionFacts reads the facts of the action op would take on ref (or, for a
// press, on the focused element).
func (s *Session) ActionFacts(ctx context.Context, op, ref, key string) (ActionFacts, error) {
	var facts ActionFacts
	err := s.do(ctx, shortTimeout, func(c context.Context) error {
		var e error
		facts, e = s.actionFactsLocked(c, op, ref, key)
		return e
	})
	return facts, err
}

// actionFactsLocked is ActionFacts for a caller that already holds the
// session lock (inside do).
func (s *Session) actionFactsLocked(c context.Context, op, ref, key string) (ActionFacts, error) {
	facts := ActionFacts{Op: op, Key: key}
	var loc string
	if ae := runAction(c, func(ac context.Context) error {
		return chromedp.Location(&loc).Do(ac)
	}); ae != nil {
		return ActionFacts{}, fmt.Errorf("reading page location: %w", ae)
	}
	facts.PageURL = loc
	// The host is derived from the location just read, not s.CurrentHost(),
	// which takes the session lock this caller already holds.
	if u, err := url.Parse(loc); err == nil && u.Hostname() != "" {
		if h, err := browserpolicy.CanonicalHost(u.Hostname()); err == nil {
			facts.Host = h
		}
	}

	var obj *runtime.RemoteObject
	targetBlanked := false
	if op == "press" {
		if ae := runAction(c, func(ac context.Context) error {
			r, exc, e := runtime.Evaluate(focusedElementScript).Do(ac)
			if e != nil {
				return e
			}
			if exc != nil {
				return fmt.Errorf("javascript error reading the focused element")
			}
			obj = r
			return nil
		}); ae != nil {
			return ActionFacts{}, fmt.Errorf("reading the focused element: %w", ae)
		}
	} else {
		e, ok := s.lookupRef(ref)
		if !ok {
			return ActionFacts{}, fmt.Errorf("%w: %s", errNoSuchRef, ref)
		}
		facts.Role = e.role
		targetBlanked = s.blankedSet()[e.backendNodeID]
		if ae := runAction(c, func(ac context.Context) error {
			var e2 error
			obj, e2 = dom.ResolveNode().WithBackendNodeID(cdp.BackendNodeID(e.backendNodeID)).Do(ac)
			return e2
		}); ae != nil {
			return ActionFacts{}, fmt.Errorf("resolving ref %s: %w", ref, ae)
		}
	}
	if obj == nil || obj.ObjectID == "" {
		// A press with nothing focused acts on the page itself.
		if op == "press" {
			return facts, nil
		}
		return ActionFacts{}, fmt.Errorf("ref %s resolved to no element", ref)
	}

	var raw actionFactsRaw
	if ae := runAction(c, func(ac context.Context) error {
		result, exc, e2 := runtime.CallFunctionOn(actionFactsScript).
			WithObjectID(obj.ObjectID).
			WithReturnByValue(true).
			Do(ac)
		if e2 != nil {
			return e2
		}
		if exc != nil {
			return fmt.Errorf("javascript error reading the element")
		}
		if result == nil {
			return fmt.Errorf("no result reading the element")
		}
		return json.Unmarshal(result.Value, &raw)
	}); ae != nil {
		return ActionFacts{}, fmt.Errorf("reading the element: %w", ae)
	}
	if !targetBlanked {
		facts.Text = normalizeActionText(raw.Text)
	}
	if facts.Role == "" {
		facts.Role = raw.Role
	}
	facts.Container = raw.Container
	facts.FormAction = urlPath(raw.FormAction)
	if op == "submit" {
		// submit posts the form without a submitter: neither a button's
		// formaction nor a link's href is where it goes.
		facts.FormAction = urlPath(raw.SubmitAction)
	}
	facts.Submits = raw.Submits
	facts.FormHasSubmit = raw.FormHasSubmit
	facts.InsideControl = raw.InsideControl
	facts.PlainLink = raw.PlainLink
	return facts, nil
}

func normalizeActionText(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}

func urlPath(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Path
}
