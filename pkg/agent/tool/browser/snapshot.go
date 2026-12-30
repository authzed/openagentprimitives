package browser

import (
	"context"
	stdjson "encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/chromedp/cdproto/accessibility"
)

// snapNode is one rendered line of an accessibility outline: a per-snapshot ref,
// the display role, the accessible name, the element's current value (form
// controls only; "" when it has none), whether that value is blanked (spec
// §3.6 — a credential placeholder was typed into it and the page has not
// navigated since), the indentation depth (by rendered ancestors), and the DOM
// backend node the ref resolves to.
type snapNode struct {
	ref     string
	role    string
	name    string
	value   string
	blanked bool
	// hidden: a form field holding a value the agent did not enter itself (one
	// the page restored from cookies or localStorage, a remembered login, text
	// a person typed); the value is never shown.
	hidden        bool
	depth         int
	backendNodeID int64
}

// refNumbering hands out refs that stay attached to one DOM node across
// snapshots of a page. A node keeps the ref it was first given for as long as
// it is in the tree; a new node always gets a number no earlier snapshot used.
// So, within one Session, a ref either resolves to the element it was minted
// for or is stale; it never moves to a different element when the page changes
// underneath it. Backend node IDs are unique only within one renderer, so the
// table must not outlive the document it was built on: Session drops it on
// every new document (clearRefs, syncDocumentLocked). A new Session starts the
// counter at e1 again, with no page open until a navigate.
type refNumbering struct {
	byBackend map[int64]string
	next      int
}

func newRefNumbering() refNumbering {
	return refNumbering{byBackend: map[int64]string{}}
}

// reset forgets every node, for a navigation. next is kept, so no ref from the
// previous page is ever reused on the new one.
func (rn *refNumbering) reset() {
	rn.byBackend = map[int64]string{}
}

// mint returns the next unused ref.
func (rn *refNumbering) mint() string {
	rn.next++
	return "e" + strconv.Itoa(rn.next)
}

// snapValues says which field values a snapshot may show: none for a blanked
// field (a credential or a person's code was typed into it), and, for any
// other text field holding a value, only one the agent itself entered.
type snapValues struct {
	blanked map[int64]bool
	// agentTyped is the exact text the agent typed into each node; a value is
	// shown only while it still equals that text.
	agentTyped map[int64]string
}

// snapshot fetches a fresh full accessibility tree and builds the ordered
// interesting-node list plus the ref map. startBackendID scopes the rendered
// lines to that node's subtree (0 = whole document). ctx must be bound to the
// chromedp browser context (i.e. called from within Session.do), and rn is the
// session's numbering, guarded by the same lock. vis is the session's current
// field-value visibility (spec §3.6): a blanked node (and its whole subtree) has
// its value redacted rather than rendered, by backendNodeID, so the redaction
// survives any re-snapshot until the page genuinely navigates
// (navigate/back/follow clear the set; see Session.clearBlanked).
//
// The blanked set is NOT pruned by AX-tree presence: Chromium OMITS a
// display:none subtree from the accessibility tree entirely, so a filled field
// hidden by a tab/accordion/"show password" toggle — still in the DOM, still
// carrying its typed value — would look "gone" to the AX tree and, if pruned,
// re-expose its value verbatim when re-shown without retyping. Blanking
// therefore persists until a real navigation, which is strictly fail-closed
// (at worst a field removed mid-document stays over-blanked until the next nav,
// a usability wart, never a leak).
func snapshot(ctx context.Context, rn *refNumbering, startBackendID int64, vis snapValues) ([]snapNode, map[string]refEntry, error) {
	var nodes []*accessibility.Node
	err := runAction(ctx, func(c context.Context) error {
		var e error
		nodes, e = accessibility.GetFullAXTree().Do(c)
		return e
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading accessibility tree: %w", err)
	}
	lines, refs := buildSnapshot(nodes, rn, startBackendID, vis)
	return lines, refs, nil
}

// buildSnapshot is the network-free half of snapshot: it turns a flat AX node
// list into the rendered-node list and ref map. It never panics on a nil node,
// a missing child id, or a detached subtree. A node whose backend ID is in
// vis.blanked never has its value populated, and its whole subtree is
// suppressed — the redaction happens here, once, rather than at render time, so
// every consumer of the returned []snapNode (read's outline, find's matched
// lines) is blind to it by construction.
//
// Refs come from rn, keyed by DOM backend node: a node seen by an earlier
// snapshot of this page keeps its ref, and a new node gets a fresh number in
// document pre-order. A node that is gone drops out of the map, so its ref
// reports stale. A node with no backend id cannot be recognized again and is
// numbered fresh every time. The walk always covers the whole document, so
// startBackendID (0 = whole document) only limits which lines are rendered to
// that node's subtree, while the returned ref map covers the whole page. An
// unknown startBackendID renders the whole document.
func buildSnapshot(nodes []*accessibility.Node, rn *refNumbering, startBackendID int64, vis snapValues) ([]snapNode, map[string]refEntry) {
	blanked := vis.blanked
	byID := make(map[accessibility.NodeID]*accessibility.Node, len(nodes))
	var roots []*accessibility.Node
	scopeFound := false
	for _, n := range nodes {
		if n == nil {
			continue
		}
		byID[n.NodeID] = n
		if n.ParentID == "" {
			roots = append(roots, n)
		}
		if startBackendID != 0 && int64(n.BackendDOMNodeID) == startBackendID {
			scopeFound = true
		}
	}
	scoped := startBackendID != 0 && scopeFound

	refs := make(map[string]refEntry)
	lines := make([]snapNode, 0, len(nodes))
	seen := make(map[accessibility.NodeID]bool, len(nodes))
	// present is the node table after this snapshot: only nodes still in the
	// tree, so the table never outgrows the page.
	present := make(map[int64]string, len(nodes))
	// scopeDepth is the depth the scope root was found at, so a scoped read
	// renders its subtree from indentation zero.
	scopeDepth := 0

	// ancestorBlanked carries down the recursion: Chrome represents a text
	// input's live rendered content as a CHILD static-text AX node (its own
	// backendNodeID, distinct from the input's), the same way it represents any
	// other visible text on the page — it is not a quirk of form controls
	// specifically, it is how the generic "visible text becomes a text/
	// statictext AX node" rendering behaves for an input's displayed value.
	// That child is the actual vector a typed credential surfaces through: the
	// input's OWN node rarely carries the text in its "value" property, but its
	// child does, in its NAME. So blanking by backendNodeID must suppress the
	// WHOLE subtree under a blanked node, not just that one node's value, or
	// the exact bytes redacted on the parent line reappear one line below it.
	var walk func(n *accessibility.Node, depth int, inScope, ancestorBlanked, insideEditable bool)
	walk = func(n *accessibility.Node, depth int, inScope, ancestorBlanked, insideEditable bool) {
		if n == nil || seen[n.NodeID] {
			return // nil child id or a cycle: never panic, never loop forever
		}
		seen[n.NodeID] = true

		if scoped && !inScope && int64(n.BackendDOMNodeID) == startBackendID {
			inScope = true
			scopeDepth = depth
		}

		backendID := int64(n.BackendDOMNodeID)
		selfBlanked := blanked[backendID]
		effectiveBlanked := ancestorBlanked || selfBlanked

		// Free text the agent did not enter is hidden. Free text is anything the
		// accessibility tree marks editable (plain or rich): text, search, email
		// and number inputs, textareas, password fields, an editable combobox
		// (an input with a datalist), a contenteditable region. Its value and
		// the text rendered inside it are suppressed like a blanked field's,
		// unless the value is exactly the text the agent typed into it since the
		// last navigation. Matching the text, not only the fact of a type, keeps
		// a type that never landed (a read-only field, a page that rejected or
		// reverted the input) from revealing the value it left there. A select is not
		// editable: its value is one of the page's own fixed options, and is
		// shown however it was chosen.
		editable := axEditable(n)
		value := axValueString(n.Value)
		typed, wasTyped := vis.agentTyped[backendID]
		hidden := editable && !insideEditable && !selfBlanked && !ancestorBlanked &&
			value != "" && (!wasTyped || value != typed)
		if hidden {
			effectiveBlanked = true
		}

		childDepth := depth
		if !n.Ignored {
			if disp, ok := interestingRole(axRole(n)); ok {
				if !ancestorBlanked {
					// Either an ordinary node, or the exact element a placeholder was
					// typed into (selfBlanked) — render it, but with its value
					// redacted rather than shown when selfBlanked.
					ref, known := rn.byBackend[backendID]
					// A second AX node on the same DOM node gets its own ref, and
					// only the first is remembered for the next snapshot.
					_, dup := present[backendID]
					if backendID == 0 || !known || dup {
						ref = rn.mint()
					}
					if backendID != 0 && !dup {
						present[backendID] = ref
					}
					var shown string
					if !selfBlanked && !hidden {
						shown = value
					}
					if !scoped || inScope {
						lines = append(lines, snapNode{
							ref:           ref,
							role:          disp,
							name:          axName(n),
							value:         shown,
							blanked:       selfBlanked,
							hidden:        hidden,
							depth:         depth - scopeDepth,
							backendNodeID: backendID,
						})
					}
					refs[ref] = refEntry{backendNodeID: backendID, role: disp}
				}
				// else: a descendant of a blanked element — e.g. the rendered-value
				// text child described above — never gets a ref or a line. The
				// typed value is redacted on the blanked ancestor's own line; it must
				// never reappear via a descendant's name.
				childDepth = depth + 1
			}
		}
		for _, cid := range n.ChildIDs {
			walk(byID[cid], childDepth, inScope, effectiveBlanked, insideEditable || editable)
		}
	}
	for _, r := range roots {
		walk(r, 0, false, false, false)
	}
	rn.byBackend = present
	return lines, refs
}

// renderOutline renders the snapshot as an indented outline, one node per line:
//
//	[e3] link "Book a flight"
//	[e4] textbox "Username" value="alice"
//	[e5] textbox "Password" value=[redacted: filled via a credential placeholder]
func renderOutline(lines []snapNode) string {
	var b strings.Builder
	for _, ln := range lines {
		b.WriteString(strings.Repeat("  ", ln.depth))
		// The whole name, uncapped: paginate already bounds every page and
		// hard-splits an over-long line, and a capped name here would hide the
		// rest of a long paragraph from every call.
		b.WriteString(formatLine(ln, ln.name))
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// renderLine renders one node's line for find's matched lines, with the name
// bounded by capName. read's outline uses formatLine with the whole name.
func renderLine(ln snapNode) string {
	return formatLine(ln, capName(ln.name))
}

// formatLine renders one node's "[ref] role "name"" line with the given name,
// appending its value when it has one. A blanked node (spec §3.6 — a
// credential placeholder was typed into it and the page has not navigated
// since) never has its value shown: the element itself still appears (ref,
// role, name), but the value is replaced with a fixed redaction marker, used by
// BOTH read's outline and find's matched lines, so neither can reveal what was
// typed.
func formatLine(ln snapNode, name string) string {
	line := fmt.Sprintf("[%s] %s %q", ln.ref, ln.role, name)
	switch {
	case ln.blanked:
		line += " value=[redacted: filled via a credential placeholder]"
	case ln.hidden:
		line += " value=[hidden: not entered by the agent]"
	case ln.value != "":
		line += fmt.Sprintf(" value=%q", ln.value)
	}
	return line
}

// capName bounds one node's accessible name to maxNameRunes, so a single huge
// text node cannot dominate a find result (read shows the whole name). A
// truncated name ends in an ellipsis and says how long the original was.
func capName(name string) string {
	n := utf8.RuneCountInString(name)
	if n <= maxNameRunes {
		return name
	}
	runes := []rune(name)
	return fmt.Sprintf("%s… (%d chars)", string(runes[:maxNameRunes]), n)
}

// interestingRole maps an AX role to its display form, reporting whether the
// role is one the outline renders. Only "interesting" roles surface; everything
// else is traversed for its children but not rendered.
func interestingRole(role string) (string, bool) {
	switch strings.ToLower(role) {
	case "rootwebarea", "webarea", "document":
		return "document", true
	case "heading":
		return "heading", true
	case "link":
		return "link", true
	case "button":
		return "button", true
	case "textbox", "textfield", "searchbox", "combobox":
		return "textbox", true
	case "list":
		return "list", true
	case "listitem":
		return "listitem", true
	case "image", "img":
		return "image", true
	case "row":
		return "row", true
	case "cell", "gridcell", "columnheader", "rowheader":
		return "cell", true
	case "statictext", "text", "paragraph":
		return "text", true
	default:
		return "", false
	}
}

// axRole returns a node's computed role as a plain string ("" if absent).
func axRole(n *accessibility.Node) string {
	if n == nil {
		return ""
	}
	return axValueString(n.Role)
}

// axName returns a node's accessible name as a plain string ("" if absent).
func axName(n *accessibility.Node) string {
	if n == nil {
		return ""
	}
	return axValueString(n.Name)
}

// axValueString decodes an AXValue's JSON-encoded value into a display string.
// The computed value is raw JSON (usually a quoted string); non-string values
// fall back to their trimmed raw form. Returns "" for a nil value.
func axValueString(v *accessibility.Value) string {
	if v == nil || len(v.Value) == 0 {
		return ""
	}
	raw := []byte(v.Value)
	var s string
	if err := stdjson.Unmarshal(raw, &s); err == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

// axEditable reports whether the accessibility tree marks n editable (its
// "editable" property, plaintext or richtext): free text a person, saved
// state or the agent can put anything into.
func axEditable(n *accessibility.Node) bool {
	for _, p := range n.Properties {
		if p != nil && p.Name == accessibility.PropertyNameEditable {
			return true
		}
	}
	return false
}
