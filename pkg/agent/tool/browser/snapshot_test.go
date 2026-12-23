package browser

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/cdp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
	full, fullRefs := buildSnapshot(nodes, &rn, 0)
	refByBackend := map[int64]string{}
	for _, ln := range full {
		refByBackend[ln.backendNodeID] = ln.ref
	}

	scoped, scopedRefs := buildSnapshot(nodes, &rn, 20)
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
	first, firstRefs := buildSnapshot(before, &rn, 0)
	second, secondRefs := buildSnapshot(after, &rn, 0)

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
	third, _ := buildSnapshot(after, &rn, 0)
	_, reusedAfterReset := firstRefs[refOf(third, 60)]
	assert.False(t, reusedAfterReset, "after a navigation no old ref is handed out again")
}
