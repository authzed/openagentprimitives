package setup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/cli/tui"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/provider"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup/builtins"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/setup/builtins/flowscreens"
	"github.com/authzed/openagentprimitives/pkg/x/credmask"
)

// keyPastedValue is the State key the pasted value lands under.
const keyPastedValue = "value"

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

// pasteFlow asks for a credential's value and stores it as typed. It is what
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

// Screens describes the flow: one question, the value.
//
// req.Provider.Prompt and req.Requirement.InlinePrompt are LLM-system-prompt
// content for the agent this flow stands in for. Do NOT show either to the
// user; the guidance below is composed from structured fields.
func (f pasteFlow) Screens(_ context.Context, req builtins.Request) ([]tui.Screen, error) {
	return []tui.Screen{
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
	}, nil
}

// Result stores the pasted value as a bearer credential.
//
// The emptiness check is not belt-and-braces: huh's accessible renderer has no
// error channel, so an input that runs out arrives here as an unanswered State
// and a nil error. Storing that leaves a credential authenticating as nobody
// behind a CLI that reported success.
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
	if req.Store == nil {
		return errors.New("paste: nowhere to store the value")
	}
	return req.Store(ctx, builtins.StoreValue{Bearer: value})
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
