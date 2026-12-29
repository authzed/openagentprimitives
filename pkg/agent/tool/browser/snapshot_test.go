package browser

import (
	stdjson "encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/cdp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// axVal builds an AXValue carrying the JSON-encoded string axValueString decodes
// — the shape GetFullAXTree returns a role/name/value in.
func axVal(s string) *accessibility.Value {
	q, _ := stdjson.Marshal(s)
	return &accessibility.Value{Type: accessibility.ValueTypeString, Value: q}
}

// blankingTree is the minimal shape the §3.6 vector lives in: a form-control
// node (the input) whose live rendered content Chrome exposes as a CHILD
// static-text node carrying the actual typed value in its NAME. The input's own
// node also carries a value, so a correct suppression hides BOTH. Backend IDs:
// root=100, input=200, value-child=300.
func blankingTree() []*accessibility.Node {
	return []*accessibility.Node{
		{
			NodeID:           "1",
			Role:             axVal("rootwebarea"),
			BackendDOMNodeID: cdp.BackendNodeID(100),
			ChildIDs:         []accessibility.NodeID{"2"},
		},
		{
			NodeID:           "2",
			Role:             axVal("textbox"),
			Name:             axVal("Password"),
			Value:            axVal("ownsecret"),
			ParentID:         "1",
			BackendDOMNodeID: cdp.BackendNodeID(200),
			ChildIDs:         []accessibility.NodeID{"3"},
		},
		{
			NodeID:           "3",
			Role:             axVal("statictext"),
			Name:             axVal("childsecret"),
			ParentID:         "2",
			BackendDOMNodeID: cdp.BackendNodeID(300),
		},
	}
}

// freshNumbering is a page's ref numbering before any snapshot, for a test
// that takes one snapshot and does not care about ref stability.
func freshNumbering() *refNumbering {
	rn := newRefNumbering()
	return &rn
}

// TestBuildSnapshotSuppressesBlankedSubtree locks the suppression MECHANISM
// (not just the plaintext-absent outcome): when the input's backend ID is
// blanked, buildSnapshot must drop the entire subtree under it — so the
// value-carrying child node produces NO line at all. This still guards if a
// future Chrome moves the rendered value onto the input's own node, and the
// converse: it must not over-suppress when nothing is blanked.
func TestBuildSnapshotSuppressesBlankedSubtree(t *testing.T) {
	nodes := blankingTree()

	// Blanked: the child's value-bearing line is gone; the input line stays but
	// redacted; neither secret appears.
	lines, refs := buildSnapshot(nodes, freshNumbering(), 0, snapValues{blanked: map[int64]bool{200: true}})
	out := renderOutline(lines)
	assert.NotContains(t, out, "childsecret", "a blanked node's value-child must be suppressed entirely")
	assert.NotContains(t, out, "ownsecret", "a blanked node's own value must be redacted")
	assert.Contains(t, out, "redacted", "the blanked node must still render, carrying the redaction marker")
	assert.Contains(t, out, "Password", "the element itself (role/name) still appears")

	require.Len(t, lines, 2, "root + the (redacted) input only — the value-child line is gone")
	assert.True(t, lines[1].blanked)
	assert.Empty(t, lines[1].value, "a blanked node carries no value")
	_, hasChildRef := refs["e3"]
	assert.False(t, hasChildRef, "a suppressed descendant gets no ref")

	// Not blanked, and the agent typed the value itself: everything renders,
	// both values present.
	lines2, _ := buildSnapshot(nodes, freshNumbering(), 0, snapValues{agentTyped: map[int64]string{200: "ownsecret"}})
	out2 := renderOutline(lines2)
	assert.Contains(t, out2, "ownsecret")
	assert.Contains(t, out2, "childsecret")
	assert.Len(t, lines2, 3, "root + input + value-child all render when nothing is blanked")
}

// TestBuildSnapshotShowsAnEditableValueOnlyWhileItIsTheAgentsText: an
// editable field's value is shown only while it equals the exact text the
// agent typed into it. A type that never landed (a read-only field, a page
// that rejected or reverted the input) leaves the page's own value, which stays
// hidden even though the agent did type into the field.
func TestBuildSnapshotShowsAnEditableValueOnlyWhileItIsTheAgentsText(t *testing.T) {
	cases := []struct {
		name       string
		agentTyped map[int64]string
		shown      bool
	}{
		{name: "never typed: value hidden", agentTyped: nil, shown: false},
		{name: "typed text is the value: shown", agentTyped: map[int64]string{200: "ownsecret"}, shown: true},
		{name: "typed text did not land: value hidden", agentTyped: map[int64]string{200: "x"}, shown: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodes := blankingTree()
			nodes[1].Properties = []*accessibility.Property{{Name: accessibility.PropertyNameEditable, Value: axVal("plaintext")}}
			lines, _ := buildSnapshot(nodes, freshNumbering(), 0, snapValues{agentTyped: tc.agentTyped})
			out := renderOutline(lines)
			assert.Contains(t, out, "Password", "the field itself always appears")
			if tc.shown {
				assert.Contains(t, out, "ownsecret")
				assert.Contains(t, out, "childsecret")
			} else {
				assert.NotContains(t, out, "ownsecret")
				assert.NotContains(t, out, "childsecret")
			}
		})
	}
}

// TestRenderLineValueFormatting documents the three render forms on one line.
func TestRenderLineValueFormatting(t *testing.T) {
	assert.Equal(t, `[e1] link "Home"`, renderLine(snapNode{ref: "e1", role: "link", name: "Home"}))
	assert.Equal(t, `[e2] textbox "User" value="alice"`,
		renderLine(snapNode{ref: "e2", role: "textbox", name: "User", value: "alice"}))
	blanked := renderLine(snapNode{ref: "e3", role: "textbox", name: "Pass", value: "ignored", blanked: true})
	assert.Contains(t, blanked, "redacted")
	assert.NotContains(t, blanked, "ignored", "a blanked line never shows the value, even if one is set")
	assert.True(t, strings.HasPrefix(blanked, `[e3] textbox "Pass"`))
}

// axNode builds one synthetic accessibility node. The backend DOM id is the
// AX id times ten so the two are easy to tell apart in a failure.
func axNode(id, parent, role, name string, backend int64, children ...string) *accessibility.Node {
	n := &accessibility.Node{
		NodeID:           accessibility.NodeID(id),
		ParentID:         accessibility.NodeID(parent),
		Role:             &accessibility.Value{Value: []byte(`"` + role + `"`)},
		BackendDOMNodeID: cdp.BackendNodeID(backend),
	}
	if name != "" {
		n.Name = &accessibility.Value{Value: []byte(`"` + name + `"`)}
	}
	for _, c := range children {
		n.ChildIDs = append(n.ChildIDs, accessibility.NodeID(c))
	}
	return n
}

// TestScopedReadKeepsFullPageRefNumbering pins that a read scoped to a ref
// numbers its subtree exactly as the full page did, and keeps the refs outside
// the subtree resolvable, so an earlier ref can never silently resolve to a
// different element.
func TestScopedReadKeepsFullPageRefNumbering(t *testing.T) {
	nodes := []*accessibility.Node{
		axNode("1", "", "RootWebArea", "page", 10, "2", "5"),
		axNode("2", "1", "list", "", 20, "3", "6"),
		axNode("3", "2", "listitem", "", 30, "4"),
		axNode("4", "3", "link", "first", 40),
		axNode("5", "1", "link", "Delete account", 50),
		axNode("6", "2", "listitem", "", 60, "7"),
		axNode("7", "6", "link", "second", 70),
	}

	rn := newRefNumbering()
	full, fullRefs := buildSnapshot(nodes, &rn, 0, snapValues{})
	refByBackend := map[int64]string{}
	for _, ln := range full {
		refByBackend[ln.backendNodeID] = ln.ref
	}

	scoped, scopedRefs := buildSnapshot(nodes, &rn, 20, snapValues{})
	require.NotEmpty(t, scoped)
	assert.Len(t, scoped, 5, "the scoped read renders only the list's subtree")
	for _, ln := range scoped {
		assert.Equal(t, refByBackend[ln.backendNodeID], ln.ref,
			"backend node %d must keep the ref the full read gave it", ln.backendNodeID)
	}
	assert.Equal(t, 0, scoped[0].depth, "the scope root renders at indentation zero")
	assert.Equal(t, fullRefs, scopedRefs, "the ref map still covers the whole page")

	deleteRef := refByBackend[50]
	require.NotEmpty(t, deleteRef)
	assert.Equal(t, int64(50), scopedRefs[deleteRef].backendNodeID,
		"a ref outside the subtree still resolves to the same element")
}

func TestPaginateBoundsEveryPage(t *testing.T) {
	long := strings.Repeat("a", 2<<20)
	multi := strings.Repeat("é漢", 40_000) // 2- and 3-byte runes
	cases := []struct {
		name  string
		input string
		limit int
	}{
		{name: "short lines: one page", input: "a\nb\nc", limit: maxPageBytes},
		{name: "2 MiB single line: split into pages within the limit", input: long, limit: maxPageBytes},
		{name: "long multi-byte line: split on rune boundaries", input: multi, limit: maxPageBytes},
		{name: "mixed short and over-long lines", input: "head\n" + long + "\ntail", limit: maxPageBytes},
		{name: "limit smaller than one rune: never an empty page", input: "漢漢", limit: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pages := paginate(tc.input, tc.limit)
			require.NotEmpty(t, pages)
			var joined strings.Builder
			for _, p := range pages {
				assert.True(t, utf8.ValidString(p), "a page must not split a rune")
				assert.NotEmpty(t, p)
				if tc.limit >= utf8.UTFMax {
					assert.LessOrEqual(t, len(p), tc.limit)
				}
				joined.WriteString(strings.ReplaceAll(p, "\n", ""))
			}
			assert.Equal(t, strings.ReplaceAll(tc.input, "\n", ""), joined.String(), "pagination loses nothing")
		})
	}
}

func TestCapNameTruncatesLongNames(t *testing.T) {
	short := strings.Repeat("x", maxNameRunes)
	assert.Equal(t, short, capName(short), "a name at the cap is unchanged")

	long := strings.Repeat("漢", maxNameRunes+100)
	got := capName(long)
	assert.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasPrefix(got, strings.Repeat("漢", maxNameRunes)+"…"))
	assert.Contains(t, got, "(612 chars)")

}

// TestRenderOutlineKeepsLongNamesWhole pins that read shows a long text node in
// full, so its tail is reachable, while paginate still bounds every page.
func TestRenderOutlineKeepsLongNamesWhole(t *testing.T) {
	long := strings.Repeat("漢", maxNameRunes+100) + " tail-words"
	out := renderOutline([]snapNode{{ref: "e1", role: "text", name: long}})
	assert.Contains(t, out, long, "the outline renders the whole name")

	huge := strings.Repeat("word ", 20_000) // ~100 KB in one node
	pages := paginate(renderOutline([]snapNode{{ref: "e1", role: "text", name: huge}}), maxPageBytes)
	require.Greater(t, len(pages), 1, "a huge node spans several pages")
	var joined strings.Builder
	for _, p := range pages {
		assert.LessOrEqual(t, len(p), maxPageBytes)
		joined.WriteString(p)
	}
	assert.Contains(t, joined.String(), strings.TrimSpace(huge), "every character is on some page")
}

// TestRefsStayOnTheirNodeAcrossSnapshots pins that a ref keeps resolving to the
// node it was minted for when the page changes: a node inserted above existing
// ones gets a new ref instead of shifting theirs, and a removed node's ref goes
// stale rather than moving to another element.
func TestRefsStayOnTheirNodeAcrossSnapshots(t *testing.T) {
	before := []*accessibility.Node{
		axNode("1", "", "RootWebArea", "page", 10, "2"),
		axNode("2", "1", "list", "", 20, "3", "5"),
		axNode("3", "2", "listitem", "", 30, "4"),
		axNode("4", "3", "link", "alpha", 40),
		axNode("5", "2", "listitem", "", 50, "6"),
		axNode("6", "5", "link", "beta", 60),
	}
	after := []*accessibility.Node{
		axNode("1", "", "RootWebArea", "page", 10, "2"),
		axNode("2", "1", "list", "", 20, "7", "5"),
		axNode("7", "2", "listitem", "", 70, "8"),
		axNode("8", "7", "link", "inserted", 80),
		axNode("5", "2", "listitem", "", 50, "6"),
		axNode("6", "5", "link", "beta", 60),
	}

	rn := newRefNumbering()
	first, firstRefs := buildSnapshot(before, &rn, 0, snapValues{})
	second, secondRefs := buildSnapshot(after, &rn, 0, snapValues{})

	refOf := func(lines []snapNode, backend int64) string {
		for _, ln := range lines {
			if ln.backendNodeID == backend {
				return ln.ref
			}
		}
		return ""
	}
	for _, backend := range []int64{10, 20, 50, 60} {
		assert.Equal(t, refOf(first, backend), refOf(second, backend), "backend node %d keeps its ref", backend)
	}

	betaRef := refOf(first, 60)
	assert.Equal(t, int64(60), secondRefs[betaRef].backendNodeID, "the beta ref still resolves to beta")

	alphaRef := refOf(first, 40)
	require.NotEmpty(t, alphaRef)
	_, stillThere := secondRefs[alphaRef]
	assert.False(t, stillThere, "a removed node's ref is stale, not reassigned")

	insertedRef := refOf(second, 80)
	_, reused := firstRefs[insertedRef]
	assert.False(t, reused, "a new node never takes a ref an earlier snapshot handed out")

	rn.reset()
	third, _ := buildSnapshot(after, &rn, 0, snapValues{})
	_, reusedAfterReset := firstRefs[refOf(third, 60)]
	assert.False(t, reusedAfterReset, "after a navigation no old ref is handed out again")
}
