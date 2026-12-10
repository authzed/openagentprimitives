package browser

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadShowsOnlyValuesTheAgentTyped: a value a field holds that the agent
// did not type itself — one the page restored from cookies or localStorage, a
// value a person typed, a remembered login — is never shown to the model, in
// the field's own line or in the text the browser renders inside it. A value
// the agent typed as plain text is shown.
func TestReadShowsOnlyValuesTheAgentTyped(t *testing.T) {
	fx := startFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><html><body><form>` +
			`<input aria-label="Restored" value="RESTORED-FROM-STATE">` +
			`<input aria-label="Remembered" type="password" value="REMEMBERED-SECRET">` +
			`<textarea aria-label="Draft">PERSON-TYPED-DRAFT</textarea>` +
			`<input aria-label="Notes">` +
			`<button type="submit">Save</button></form></body></html>`))
	}))
	fx.rt.Spec.Interaction = "act"
	tools := fx.synthTools(t, false)
	require.False(t, run(t, toolBy(t, tools, "navigate"), map[string]any{"url": fx.siteBase + "/"}).IsError)

	notes := refByName(t, tools, "Notes")
	require.False(t, run(t, toolBy(t, tools, "type"), map[string]any{"ref": notes, "text": "AGENT-TYPED-NOTE"}).IsError)

	page := run(t, toolBy(t, tools, "read"), map[string]any{})
	require.False(t, page.IsError, page.Content)
	for _, hidden := range []string{"RESTORED-FROM-STATE", "REMEMBERED-SECRET", "PERSON-TYPED-DRAFT"} {
		assert.NotContains(t, page.Content, hidden, "a value the agent did not type must not reach the model")
	}
	assert.Contains(t, page.Content, "AGENT-TYPED-NOTE", "what the agent typed itself is shown")
	assert.Contains(t, page.Content, `"Restored"`, "the field itself still appears")

	found := run(t, toolBy(t, tools, "find"), map[string]any{"text": "RESTORED"})
	assert.NotContains(t, found.Content, "RESTORED-FROM-STATE")
}
