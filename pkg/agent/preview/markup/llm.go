package markup

import (
	"context"
	"fmt"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
)

// NewWithLLM builds a markup generator over an already-authenticated
// llm.Provider — the session's own provider, for one whose credential rotates
// and so cannot be handed to the key-based constructors. The request is
// isolated exactly as theirs are: the fixed system prompt, the instruction as
// the only user message, no history and no tools.
func NewWithLLM(p llm.Provider, model string) Provider {
	return &llmProvider{p: p, model: model}
}

type llmProvider struct {
	p     llm.Provider
	model string
}

func (l *llmProvider) Name() string { return l.p.Name() }

func (l *llmProvider) Generate(ctx context.Context, instruction string) (string, error) {
	resp, err := l.p.Send(ctx, llm.Request{
		Model:     l.model,
		MaxTokens: 1024,
		System:    []llm.SystemBlock{{Text: buildSystemPrompt()}},
		Messages:  []llm.Message{{Role: "user", Content: []llm.ContentBlock{{Type: "text", Text: instruction}}}},
	})
	if err != nil {
		return "", fmt.Errorf("markup: %s: %w", l.p.Name(), err)
	}
	var buf strings.Builder
	for _, b := range resp.Content {
		if b.Type == "text" {
			buf.WriteString(b.Text)
		}
	}
	raw := strings.TrimSpace(buf.String())
	raw = strings.TrimPrefix(raw, "```html")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("markup: model produced no text content")
	}
	return raw, nil
}

// unavailable is what NewForProvider returns for a provider it has no
// key-based client for. It fails every call rather than falling through to
// another vendor, which would send that provider's credential to the wrong
// API.
type unavailable struct{ provider string }

func (u unavailable) Name() string { return u.provider }

func (u unavailable) Generate(context.Context, string) (string, error) {
	return "", fmt.Errorf("markup: no key-based generator for provider %q; build it with NewWithLLM", u.provider)
}
