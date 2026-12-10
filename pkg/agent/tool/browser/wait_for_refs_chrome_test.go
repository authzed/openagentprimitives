package browser

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWaitForKeepsTheCallersRefs: wait_for only checks whether something is
// present, so it must not replace the refs the caller already holds. A page
// that inserts an element ahead of the one the caller found would otherwise
// renumber the refs, and the caller's ref would quietly point at the new
// element.
func TestWaitForKeepsTheCallersRefs(t *testing.T) {
	fx := startFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><body><div id="top"></div>` +
			`<button>Target button</button>` +
			`<script>setTimeout(function(){` +
			`var b=document.createElement('button');b.textContent='Inserted button';` +
			`document.getElementById('top').appendChild(b);` +
			`var p=document.createElement('p');p.textContent='Ready now';document.body.appendChild(p);` +
			`},700);</script></body></html>`))
	}))
	tools := fx.synthTools(t, false)
	sess := tools[0].(*browserTool).sess

	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": fx.siteBase + "/"}).IsError)
	ref := refByName(t, tools, "Target button")
	before, ok := sess.lookupRef(ref)
	require.True(t, ok)

	res := run(t, toolBy(t, tools, "wait_for"), map[string]any{"text": "Ready now", "seconds": 10})
	require.False(t, res.IsError, "wait_for: %s", res.Content)

	after, ok := sess.lookupRef(ref)
	require.True(t, ok, "the caller's ref must still resolve")
	assert.Equal(t, before.backendNodeID, after.backendNodeID, "the caller's ref must still name the element it was found for")
}
