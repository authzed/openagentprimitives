package browser

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadShowsOnlyValuesTheAgentTyped: a free-text value the agent did not
// type itself — one the page restored from cookies or localStorage, a value a
// person typed, a remembered login — is never shown to the model, in the
// field's own line or in the text the browser renders inside it. A value the
// agent typed as plain text is shown. A select's value is one of the page's own
// fixed options, so it is shown however it was chosen.
func TestReadShowsOnlyValuesTheAgentTyped(t *testing.T) {
	fx := startFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><body><form>` +
			`<input aria-label="Restored" value="RESTORED-FROM-STATE">` +
			`<input aria-label="Remembered" type="password" value="REMEMBERED-SECRET">` +
			`<textarea aria-label="Draft">PAGE-TEXT-IN-TEXTAREA</textarea>` +
			`<input aria-label="Notes">` +
			`<input aria-label="City" list="cities" value="PAGE-FILLED-COMBO">` +
			`<datalist id="cities"><option value="Paris"></option><option value="Rome"></option></datalist>` +
			`<select aria-label="Plan"><option>Basic</option><option selected>PRESELECTED-PLAN</option></select>` +
			`<select aria-label="Region" id="region"><option>North</option><option>SAVED-STATE-REGION</option></select>` +
			`<script>document.getElementById('region').value='SAVED-STATE-REGION';</script>` +
			`<div aria-label="Editor" contenteditable="true">RICH-PAGE-TEXT</div>` +
			`<input aria-label="Locked" readonly value="READONLY-INPUT-VALUE">` +
			`<textarea aria-label="LockedArea" readonly>READONLY-TEXTAREA-VALUE</textarea>` +
			`<input aria-label="Rejecting" id="rejecting" value="REJECTED-INPUT-VALUE">` +
			`<input aria-label="Reverting" id="reverting" value="REVERTED-INPUT-VALUE">` +
			`<script>` +
			`document.getElementById('rejecting').addEventListener('beforeinput',function(e){e.preventDefault();});` +
			`var rv=document.getElementById('reverting');rv.addEventListener('input',function(){rv.value='REVERTED-INPUT-VALUE';});` +
			`</script>` +
			`<button type="submit">Save</button></form></body></html>`))
	}))
	fx.rt.Spec.Interaction = "act"
	tools := fx.synthTools(t, false)
	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": fx.siteBase + "/"}).IsError)

	notes := refByName(t, tools, "Notes")
	require.False(t, run(t, toolBy(t, tools, "type"), map[string]any{"ref": notes, "text": "AGENT-TYPED-NOTE"}).IsError)
	// Typing into a field that already holds a value the agent did not type
	// REPLACES that value: the field then holds only the agent's text, so
	// showing it back does not show the restored value along with it.
	for _, field := range []struct{ name, text string }{
		{"Restored", "AGENT-TYPED-OVER-RESTORED"},
		{"Draft", "AGENT-TYPED-OVER-DRAFT"},
	} {
		ref := refByName(t, tools, field.name)
		require.False(t, run(t, toolBy(t, tools, "type"), map[string]any{"ref": ref, "text": field.text}).IsError)
	}

	// A type that never lands leaves the page's own value in place. Whether the
	// call reports success or not, that value is not the agent's text and must
	// stay hidden.
	for _, name := range []string{"Locked", "LockedArea", "Rejecting", "Reverting"} {
		ref := refByName(t, tools, name)
		run(t, toolBy(t, tools, "type"), map[string]any{"ref": ref, "text": "x"})
	}

	page := run(t, toolBy(t, tools, "read"), map[string]any{})
	require.False(t, page.IsError, page.Content)
	for _, hidden := range []string{
		"RESTORED-FROM-STATE", "REMEMBERED-SECRET", "PAGE-TEXT-IN-TEXTAREA", "PAGE-FILLED-COMBO", "RICH-PAGE-TEXT",
		"READONLY-INPUT-VALUE", "READONLY-TEXTAREA-VALUE", "REJECTED-INPUT-VALUE", "REVERTED-INPUT-VALUE",
	} {
		assert.NotContains(t, page.Content, hidden, "a free-text value the agent did not type must not reach the model")
	}
	assert.Contains(t, page.Content, "AGENT-TYPED-NOTE", "what the agent typed itself is shown")
	assert.Contains(t, page.Content, "AGENT-TYPED-OVER-RESTORED", "what the agent typed over a restored value is shown")
	assert.Contains(t, page.Content, "AGENT-TYPED-OVER-DRAFT", "what the agent typed over a textarea's text is shown")
	assert.Contains(t, page.Content, `"Restored"`, "the field itself still appears")
	assert.Contains(t, page.Content, "PRESELECTED-PLAN", "a select the page preselected shows its option")
	assert.Contains(t, page.Content, "SAVED-STATE-REGION", "a select set from saved state shows its option")

	found := run(t, toolBy(t, tools, "find"), map[string]any{"text": "RESTORED"})
	assert.NotContains(t, found.Content, "RESTORED-FROM-STATE")
}
