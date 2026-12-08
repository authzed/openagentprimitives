package setup

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/cli/tui"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/authkind"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/provider"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup/builtins"
)

func TestCanPaste(t *testing.T) {
	assert.True(t, canPaste(nil), "an inline-prompt requirement is one value in one env var")
	assert.True(t, canPaste(&provider.Provider{Shape: "bearer"}))
	assert.False(t, canPaste(&provider.Provider{Shape: "oauth"}), "an oauth bundle is not one pasted value")
	assert.False(t, canPaste(&provider.Provider{Shape: "kubeconfig"}))
}

// TestPasteFlowResultFailsClosed is the contract builtins' registry-wide tests
// hold every registered flow to. This flow is not registered, so it answers to
// it here: an unanswered, blank, or nil State must never reach Store.
func TestPasteFlowResultFailsClosed(t *testing.T) {
	blank := tui.NewState()
	blank.Set(keyPastedValue, "   ")

	cases := []struct {
		name string
		st   *tui.State
	}{
		{name: "nil State: refused, nothing stored", st: nil},
		{name: "unanswered State: refused, nothing stored", st: tui.NewState()},
		{name: "blank answer: refused, nothing stored", st: blank},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stored := 0
			req := builtins.Request{
				// No Provider: nothing declares a format, so the emptiness
				// refusal is the only thing that can refuse this.
				IdentityName: "demo-bot",
				Store: func(context.Context, builtins.StoreValue) error {
					stored++
					return nil
				},
			}
			require.Error(t, pasteFlow{}.Result(context.Background(), req, tc.st))
			assert.Zero(t, stored)
		})
	}
}

// TestPasteGuidanceFitsTheNoteWidth guards the lines this package composes.
// The provider's own instructions are exempt, which is why the provider here
// carries none.
func TestPasteGuidanceFitsTheNoteWidth(t *testing.T) {
	const sourceHint = "whoever supplied this"

	cases := []struct {
		name     string
		provider *provider.Provider
		check    func(t *testing.T, out string)
	}{
		{
			name:     "a provider with no instructions: fits, and no source hint is invented for it",
			provider: &provider.Provider{ID: "some-api-key", Shape: "bearer"},
			check: func(t *testing.T, out string) {
				assert.NotContains(t, out, sourceHint)
			},
		},
		{
			name:     "no provider: fits, and says where the value comes from",
			provider: nil,
			check: func(t *testing.T, out string) {
				assert.Contains(t, out, sourceHint)
				assert.Contains(t, out, "documentation")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := builtins.Request{
				Provider: tc.provider,
				Requirement: authkind.CredentialRequirement{
					SuggestedName: "a-credential-with-a-long-name",
					Inject:        authkind.Injection{EnvVar: "A_RATHER_LONG_ENVIRONMENT_VARIABLE_NAME"},
				},
				IdentityName: "demo-bot",
			}
			screens, err := pasteFlow{}.Screens(context.Background(), req)
			require.NoError(t, err)

			var out bytes.Buffer
			_, err = tui.Run(context.Background(), screens, tui.Options{
				Theme: tui.NewTheme(tui.Caps{}),
				In:    strings.NewReader("a-value\n"),
				Out:   &out,
			})
			require.NoError(t, err)
			assert.Empty(t, tui.RailedNoteBudget().Overflows(out.String()))
			assert.Contains(t, out.String(), "A_RATHER_LONG_ENVIRONMENT_VARIABLE_NAME")
			tc.check(t, out.String())
		})
	}
}
