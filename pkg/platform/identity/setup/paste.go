package setup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/authzed/openagentprimitives/pkg/cli/tui"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/provider"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup/builtins"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup/builtins/flowscreens"
	"github.com/authzed/openagentprimitives/pkg/x/credmask"
)

// The State keys this flow's screens answer under.
const (
	// keyPastedValue is the value as the hidden one-line field took it.
	keyPastedValue = "value"
	// keyValueLines is how a value with whitespace in it is to be stored: one of
	// the two choices below.
	keyValueLines = "value-lines"
	// keyMultilineValue is the value as re-entered in the multi-line field.
	keyMultilineValue = "multiline-value"
)

// The answers to keyValueLines.
const (
	// linesReenter discards what the one-line field took and asks again in a
	// field that keeps line breaks.
	linesReenter = "reenter"
	// linesKeep stores what the one-line field took, exactly as entered.
	linesKeep = "keep"
)

// shapeBearer is the provider shape a single pasted value satisfies.
const shapeBearer = "bearer"

// canPaste reports whether a requirement can be satisfied by one pasted value.
// A nil provider is the inline-prompt path, whose credential is by construction
// a single value projected into one env var. A provider has to say so itself:
// an oauth bundle or a kubeconfig stored from one pasted line would be a
// credential of the wrong type that resolves cleanly and fails at first use.
func canPaste(prov *provider.Provider) bool {
	return prov == nil || prov.Shape == shapeBearer
}

// pasteFlow asks for a credential's value and stores it as entered. It is what
// the engine runs for a requirement with no builtin flow when the LLM-driven
// agent that would normally handle it cannot start.
//
// It is constructed by the engine rather than registered with builtins: the
// registry is keyed by the name a provider declares in `builtin:`, and this is
// the flow for requirements whose provider declares none, or which have no
// provider at all. Being engine-built is also what lets it hold Caps, which a
// registered flow's Request deliberately does not carry.
type pasteFlow struct {
	// caps decides whether the value can be hidden as it is typed; see
	// tui.NewSecret for why that is a property of the driver.
	caps tui.Caps
}

// Name is not a registry name; it only prefixes this flow's errors.
func (pasteFlow) Name() string { return "paste" }

// Screens describes the flow: the value, and — only for a requirement with no
// provider — what to do about a value that may have lost its line breaks.
//
// The value is asked for in a hidden one-line field first, always. That field
// cannot hold a line break: a pasted private key or JSON document arrives with
// every line break replaced by a space. A provider's declared format refuses
// such a value on its own. With no provider nothing describes the format, and
// whitespace is the only trace the flattening leaves — one a passphrase leaves
// too. So a value with whitespace in it is not stored until the user has said
// which it is: keep it as entered, or enter it again in a field that keeps
// line breaks and, having no hidden mode, shows the value while it is entered.
//
// The two follow-up screens are offered only on a run that can read several
// lines (tui.State.MultilineInput). A line-oriented run reads one line however
// it is asked, so there the value is stored as that one line.
//
// req.Provider.Prompt and req.Requirement.InlinePrompt are LLM-system-prompt
// content for the agent this flow stands in for. Do NOT show either to the
// user; the guidance below is composed from structured fields.
func (f pasteFlow) Screens(_ context.Context, req builtins.Request) ([]tui.Screen, error) {
	screens := []tui.Screen{
		tui.NewSecret(f.caps, tui.TextOpts{
			QuestionOpts: tui.QuestionOpts{
				ID:        "value",
				Label:     "Value",
				Key:       keyPastedValue,
				Title:     "Paste the value",
				Guidance:  func(*tui.State) string { return pasteGuidance(req) },
				Addresses: []tui.Address{flowscreens.DocsAddress(req.Provider)},
				NoteLabel: "Value",
				NoteValue: credmask.Mask,
			},
			Check: flowscreens.TokenShapeCheck(req.Provider),
		}),
	}
	if req.Provider != nil {
		return screens, nil
	}
	return append(screens,
		tui.NewChoice(tui.ChoiceOpts{
			QuestionOpts: tui.QuestionOpts{
				ID:       "lines",
				Label:    "Line breaks",
				Key:      keyValueLines,
				Title:    "How should this value be stored?",
				Guidance: func(*tui.State) string { return linesGuidance },
				Skip:     func(st *tui.State) bool { return !needsLinesAnswer(req, st) },
			},
			Options: []tui.Choice{
				{Label: "Enter it again, as a multi-line value", Value: linesReenter},
				{Label: "Keep it as one line, exactly as entered", Value: linesKeep},
			},
			// The default is the answer silence gives, so it is the one that
			// cannot store a flattened credential unnoticed: re-entering leads
			// to a field that refuses an empty answer, where keeping leads
			// straight to the Secret.
			Default: func() string { return linesReenter },
		}),
		tui.NewMultiline(tui.TextOpts{
			QuestionOpts: tui.QuestionOpts{
				ID:        "multiline",
				Label:     "Multi-line",
				Key:       keyMultilineValue,
				Title:     "Paste the value, with its line breaks",
				Guidance:  func(*tui.State) string { return multilineGuidance },
				Skip:      func(st *tui.State) bool { return !needsLinesAnswer(req, st) || st.Get(keyValueLines) != linesReenter },
				NoteLabel: "Stored as",
				// Not credmask.Mask: it shows a value's last four characters,
				// and how many lines there were is all this line is for.
				NoteValue: func(v string) string {
					return fmt.Sprintf("the re-entered value (%d lines)", strings.Count(v, "\n")+1)
				},
			},
		}),
	), nil
}

// The guidance for the two follow-up screens. Hand-wrapped to the note's column
// budget, which this package's tests assert.
const (
	linesGuidance = "The value you entered has spaces in it.\n" +
		"If it was pasted from several lines, such\n" +
		"as a private key, each line break is now\n" +
		"a space and it will not work as stored.\n" +
		"\n" +
		"A multi-line value is entered in a field\n" +
		"that shows it on screen as you enter it."

	multilineGuidance = "This field keeps line breaks.\n" +
		"The value is VISIBLE ON SCREEN while you\n" +
		"enter it."
)

// needsLinesAnswer reports whether the value just entered may be stored only
// once the user has said how: there is no provider to judge its format, it has
// whitespace in it, and this run could take it again with its line breaks.
//
// Screens and Result both go through it, so what is asked and what is required
// cannot come apart.
func needsLinesAnswer(req builtins.Request, st *tui.State) bool {
	return req.Provider == nil && st.MultilineInput() && hasWhitespace(strings.TrimSpace(st.Get(keyPastedValue)))
}

// hasWhitespace reports whether v contains any whitespace at all.
func hasWhitespace(v string) bool { return strings.IndexFunc(v, unicode.IsSpace) >= 0 }

// Result stores the pasted value as a bearer credential.
//
// The emptiness check is not belt-and-braces: huh's accessible renderer has no
// error channel, so an input that runs out arrives here as an unanswered State
// and a nil error. Storing that leaves a credential authenticating as nobody
// behind a CLI that reported success.
//
// Nor is the second look at the follow-up: the screens decide what is ASKED,
// and this decides what is STORED. A value that needed an answer about its
// line breaks is refused here unless that answer is in the State, whatever
// became of the screen that should have collected it.
func (pasteFlow) Result(ctx context.Context, req builtins.Request, st *tui.State) error {
	if st == nil {
		return errors.New("paste: no value was supplied")
	}
	value := strings.TrimSpace(st.Get(keyPastedValue))
	if value == "" {
		return errors.New("paste: no value was supplied")
	}
	if req.Provider != nil {
		if err := provider.ValidateToken(*req.Provider, value); err != nil {
			return fmt.Errorf("paste: %w", err)
		}
	}
	if needsLinesAnswer(req, st) {
		switch st.Get(keyValueLines) {
		case linesKeep:
			// Stored as the one-line field took it.
		case linesReenter:
			if value = multilineValue(st.Get(keyMultilineValue)); value == "" {
				return errors.New("paste: no multi-line value was supplied")
			}
		default:
			return errors.New("paste: the value has spaces in it, and whether it is one line or several was not answered")
		}
	}
	if req.Store == nil {
		return errors.New("paste: nowhere to store the value")
	}
	return req.Store(ctx, builtins.StoreValue{Bearer: value})
}

// multilineValue is a re-entered value as it is stored: interior line breaks
// untouched, nothing but whitespace removed from the ends, and — when it spans
// more than one line — exactly one newline at the end.
//
// The final newline is the one end-of-value decision with a wrong answer.
// What a multi-line credential is copied from is a text file, which ends in
// one, and a selection or a paste routinely loses it or gains several. The
// formats that do not care whether it is there (JSON, YAML, most PEM readers)
// are unharmed by it; OpenSSH's private-key reader rejects a key without it.
// So it is normalized to what the file had rather than to what the clipboard
// happened to carry. A value that is one line after all gets none: there a
// trailing newline is never part of the secret.
func multilineValue(v string) string {
	v = strings.TrimRight(v, " \t\r\n")
	if strings.TrimSpace(v) == "" {
		return ""
	}
	if !strings.Contains(v, "\n") {
		return strings.TrimSpace(v)
	}
	return v + "\n"
}

// Verify reports unsupported. It is never consulted: builtins.VerifyCredential
// dispatches on the provider's registered builtin, which the requirements this
// flow handles do not have, and falls through to the provider's declarative
// probe on its own.
func (pasteFlow) Verify(context.Context, builtins.VerifyRequest) (builtins.VerifyResult, error) {
	return builtins.VerifyResult{Status: builtins.VerifyUnsupported, Detail: "a pasted value has no probe of its own"}, nil
}

// pasteGuidance is what the user reads above the field: which credential this
// is and what reads it, followed by the provider's own verbatim instructions
// for obtaining one when it has any. A requirement with no provider has nobody
// to supply instructions, and its InlinePrompt is not for the user (see
// Screens), so it gets one line saying where such a value comes from.
//
// The provider's instructions are prose we do not author and do not reflow — a
// line that wraps is untidy, not broken. What this function composes itself is
// kept inside the note's column budget, which this package's tests assert.
func pasteGuidance(req builtins.Request) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Setting %q for %q.\n", req.Requirement.SuggestedName, req.IdentityName)
	if env := req.Requirement.Inject.EnvVar; env != "" {
		// The name on a line of its own: it is as long as its toolkit made it.
		fmt.Fprintf(&b, "The agent's tools read it as:\n  %s\n", env)
	}
	switch {
	case req.Provider == nil:
		b.WriteString("\nGet the value from whoever supplied this\ntoolkit, or from its documentation.\n")
	case strings.TrimSpace(req.Provider.Instructions) != "":
		b.WriteString("\n")
		b.WriteString(strings.TrimRight(req.Provider.Instructions, "\n"))
		b.WriteString("\n")
	}
	b.WriteString("\nIt is stored in a Secret in this cluster.\n")
	return strings.TrimRight(b.String(), "\n")
}
