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
	FormAction    string `json:"formAction"`    // URL path of the target's link href, else of its enclosing form's action; "" for a same-page link
	Container     string `json:"container"`     // a stable id for the nearest ancestor container
	Host          string `json:"host"`          // the page's canonical host
	PageURL       string `json:"pageURL"`       // the page's URL
	Submits       bool   `json:"submits"`       // the target is a form submit control
	FormHasSubmit bool   `json:"formHasSubmit"` // the target's form has a submit control
	InsideControl bool   `json:"insideControl"` // the target sits inside another clickable control (button, link, handler)
	Key           string `json:"key,omitempty"` // the key a press sends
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
	Container     string `json:"container"`
	Text          string `json:"text"`
	Submits       bool   `json:"submits"`
	FormHasSubmit bool   `json:"formHasSubmit"`
	InsideControl bool   `json:"insideControl"`
	Role          string `json:"role"`
}

// actionFactsScript runs with `this` bound to the target element. It walks
// only structure and labels; it never reads a field's value.
const actionFactsScript = `function() {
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
    var attr = (link.getAttribute("href") || "").trim().toLowerCase();
    if (attr === "" || attr.charAt(0) === "#" || attr.indexOf("javascript:") === 0) { return true; }
    return link.href.split("#")[0] === document.location.href.split("#")[0];
  }
  // A ref can name a bare text node (the read tools mint one for StaticText),
  // which has no closest(); structure is read from its parent element then.
  var el = this.nodeType === 1 ? this : this.parentElement;
  // A click on (or inside) a link follows the link, not the enclosing form,
  // so the link's own href is read first. The form's action is reported only
  // when there is no link.
  var formAction = "";
  var form = el ? el.closest("form") : null;
  var link = el ? el.closest("a[href]") : null;
  if (link && link.href) {
    if (!isSamePage(link)) { formAction = link.href; }
  } else if (form && form.getAttribute("action")) {
    formAction = form.action;
  }
  // A click on an element nested inside a submit button reaches that button
  // and submits the form, so it counts as a submit too.
  var outer = this.parentElement;
  var nearestControl = outer ? outer.closest("button, input") : null;
  // insideControl reports that the target sits inside another interactive
  // element a click on it would also activate: a button, a link, or an
  // element with an inline click handler or a button/link role. A label is
  // deliberately not on the list: clicking its text only focuses its field.
  var insideControl = !!(outer && outer.closest("button, a[href], input, select, summary, [onclick], [role=button], [role=link], [role=menuitem], [role=tab], [role=option]"));
  var container = containerOf(this.parentElement);
  return {
    formAction: formAction,
    container: container,
    text: text(this),
    submits: isSubmitControl(this) || isSubmitControl(nearestControl),
    insideControl: insideControl,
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
	facts.Submits = raw.Submits
	facts.FormHasSubmit = raw.FormHasSubmit
	facts.InsideControl = raw.InsideControl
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
