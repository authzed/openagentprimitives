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
// the display role, the accessible name, the indentation depth (by rendered
// ancestors), and the DOM backend node the ref resolves to.
type snapNode struct {
	ref           string
	role          string
	name          string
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

// snapshot fetches a fresh full accessibility tree and builds the ordered
// interesting-node list plus the ref map. startBackendID scopes the rendered
// lines to that node's subtree (0 = whole document). ctx must be bound to the
// chromedp browser context (i.e. called from within Session.do), and rn is the
// session's numbering, guarded by the same lock.
func snapshot(ctx context.Context, rn *refNumbering, startBackendID int64) ([]snapNode, map[string]refEntry, error) {
	var nodes []*accessibility.Node
	err := runAction(ctx, func(c context.Context) error {
		var e error
		nodes, e = accessibility.GetFullAXTree().Do(c)
		return e
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading accessibility tree: %w", err)
	}
	lines, refs := buildSnapshot(nodes, rn, startBackendID)
	return lines, refs, nil
}

// buildSnapshot is the network-free half of snapshot: it turns a flat AX node
// list into the rendered-node list and ref map. It never panics on a nil node,
// a missing child id, or a detached subtree.
//
// Refs come from rn, keyed by DOM backend node: a node seen by an earlier
// snapshot of this page keeps its ref, and a new node gets a fresh number in
// document pre-order. A node that is gone drops out of the map, so its ref
// reports stale. A node with no backend id cannot be recognized again and is
// numbered fresh every time. The walk always covers the whole document, so
// startBackendID (0 = whole document) only limits which lines are rendered to
// that node's subtree, while the returned ref map covers the whole page. An
// unknown startBackendID renders the whole document.
func buildSnapshot(nodes []*accessibility.Node, rn *refNumbering, startBackendID int64) ([]snapNode, map[string]refEntry) {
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

	var walk func(n *accessibility.Node, depth int, inScope bool)
	walk = func(n *accessibility.Node, depth int, inScope bool) {
		if n == nil || seen[n.NodeID] {
			return // nil child id or a cycle: never panic, never loop forever
		}
		seen[n.NodeID] = true

		if scoped && !inScope && int64(n.BackendDOMNodeID) == startBackendID {
			inScope = true
			scopeDepth = depth
		}

		childDepth := depth
		if !n.Ignored {
			if disp, ok := interestingRole(axRole(n)); ok {
				backend := int64(n.BackendDOMNodeID)
				ref, known := rn.byBackend[backend]
				// A second AX node on the same DOM node gets its own ref, and
				// only the first is remembered for the next snapshot.
				_, dup := present[backend]
				if backend == 0 || !known || dup {
					ref = rn.mint()
				}
				if backend != 0 && !dup {
					present[backend] = ref
				}
				refs[ref] = refEntry{backendNodeID: backend, role: disp}
				if !scoped || inScope {
					lines = append(lines, snapNode{
						ref:           ref,
						role:          disp,
						name:          axName(n),
						depth:         depth - scopeDepth,
						backendNodeID: int64(n.BackendDOMNodeID),
					})
				}
				childDepth = depth + 1
			}
		}
		for _, cid := range n.ChildIDs {
			walk(byID[cid], childDepth, inScope)
		}
	}
	for _, r := range roots {
		walk(r, 0, false)
	}
	rn.byBackend = present
	return lines, refs
}

// renderOutline renders the snapshot as an indented outline, one node per line:
//
//	[e3] link "Book a flight"
func renderOutline(lines []snapNode) string {
	var b strings.Builder
	for _, ln := range lines {
		b.WriteString(strings.Repeat("  ", ln.depth))
		// The whole name, uncapped: paginate already bounds every page and
		// hard-splits an over-long line, and a capped name here would hide the
		// rest of a long paragraph from every call.
		fmt.Fprintf(&b, "[%s] %s %q\n", ln.ref, ln.role, ln.name)
	}
	return strings.TrimRight(b.String(), "\n")
}

// capName bounds one node's accessible name to maxNameRunes, so a single huge
// text node cannot dominate a find result (read shows the whole name). A truncated name ends in an
// ellipsis and says how long the original was.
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
