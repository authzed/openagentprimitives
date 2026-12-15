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

// TestPasteFlowResultRequiresTheLineBreakAnswer is the store-side half of the
// follow-up. The screens decide what is asked; Result must refuse on its own a
// value that needed the answer and arrived without it.
func TestPasteFlowResultRequiresTheLineBreakAnswer(t *testing.T) {
	const spaced = "one two three"
	bearer := &provider.Provider{ID: "some-api-key", Shape: "bearer"}

	cases := []struct {
		name      string
		provider  *provider.Provider
		multiline bool // whether the run could read several lines
		answers   map[string]string
		want      string // "" means refused
	}{
		{
			name:      "spaces, follow-up never answered: refused, nothing stored",
			multiline: true,
			answers:   map[string]string{keyPastedValue: spaced},
		},
		{
			name:      "spaces, an answer no choice offered: refused, nothing stored",
			multiline: true,
			answers:   map[string]string{keyPastedValue: spaced, keyValueLines: "yes"},
		},
		{
			name:      "spaces, kept: stored exactly as entered",
			multiline: true,
			answers:   map[string]string{keyPastedValue: spaced, keyValueLines: linesKeep},
			want:      spaced,
		},
		{
			name:      "spaces, re-entered: the multi-line value is stored, not the flattened one",
			multiline: true,
			answers:   map[string]string{keyPastedValue: spaced, keyValueLines: linesReenter, keyMultilineValue: "one\ntwo\nthree"},
			want:      "one\ntwo\nthree\n",
		},
		{
			name:      "spaces, re-entry chosen but never made: refused, nothing stored",
			multiline: true,
			answers:   map[string]string{keyPastedValue: spaced, keyValueLines: linesReenter},
		},
		{
			name:      "spaces, re-entry blank: refused, nothing stored",
			multiline: true,
			answers:   map[string]string{keyPastedValue: spaced, keyValueLines: linesReenter, keyMultilineValue: " \n\n"},
		},
		{
			name:      "no whitespace, nothing else answered: stored",
			multiline: true,
			answers:   map[string]string{keyPastedValue: "onetwothree"},
			want:      "onetwothree",
		},
		{
			name:      "no whitespace, a stray re-entered value: ignored, the entered value is stored",
			multiline: true,
			answers:   map[string]string{keyPastedValue: "onetwothree", keyValueLines: linesReenter, keyMultilineValue: "other"},
			want:      "onetwothree",
		},
		{
			name:      "spaces on a line-oriented run: stored as one line, there being no follow-up to answer",
			multiline: false,
			answers:   map[string]string{keyPastedValue: spaced},
			want:      spaced,
		},
		{
			name:      "spaces with a provider that declares no format: stored, the follow-up is not for it",
			provider:  bearer,
			multiline: true,
			answers:   map[string]string{keyPastedValue: spaced},
			want:      spaced,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := tui.NewState()
			st.SetBool(tui.KeyMultilineInput, tc.multiline)
			for k, v := range tc.answers {
				st.Set(k, v)
			}
			var stored []string
			req := builtins.Request{
				Provider:     tc.provider,
				IdentityName: "demo-bot",
				Store: func(_ context.Context, v builtins.StoreValue) error {
					stored = append(stored, v.Bearer)
					return nil
				},
			}
			err := pasteFlow{}.Result(context.Background(), req, st)
			if tc.want == "" {
				require.Error(t, err)
				assert.Empty(t, stored)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{tc.want}, stored)
		})
	}
}

// TestMultilineValue pins the ends of a re-entered value; see multilineValue
// for why a value of several lines ends in exactly one newline.
func TestMultilineValue(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "several lines, no final newline: one added", in: "a\nb", want: "a\nb\n"},
		{name: "several lines, several final newlines: one kept", in: "a\nb\n\n\n", want: "a\nb\n"},
		{name: "several lines, trailing spaces: removed before the newline", in: "a\nb  \n", want: "a\nb\n"},
		{name: "interior blank line and indentation: untouched", in: "a\n\n  b\n", want: "a\n\n  b\n"},
		{name: "one line after all: no newline", in: "  a b \n", want: "a b"},
		{name: "nothing but whitespace: empty", in: " \n\t\n", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, multilineValue(tc.in))
		})
	}
}

// TestPasteFollowUpGuidanceFitsTheNoteWidth guards the two blocks the follow-up
// screens show, and that the one saying the value will be visible says so.
func TestPasteFollowUpGuidanceFitsTheNoteWidth(t *testing.T) {
	assert.Empty(t, tui.RailedNoteBudget().Overflows(linesGuidance))
	assert.Empty(t, tui.RailedNoteBudget().Overflows(multilineGuidance))
	assert.Contains(t, linesGuidance, "shows it on screen")
	assert.Contains(t, multilineGuidance, "VISIBLE ON SCREEN")
}
