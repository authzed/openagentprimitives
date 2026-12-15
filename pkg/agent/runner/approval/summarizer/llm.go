package summarizer

import (
	"context"
	"fmt"
	"strings"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
)

// NewWithLLM uses an authenticated provider with an isolated request: no chat
// history, tools or primary-agent output ever enters this summarizer.
func NewWithLLM(p llm.Provider, model string) Provider {
	return &neutral{p: p, model: model, cache: NewCache(1024)}
}

type neutral struct {
	p     llm.Provider
	model string
	cache *Cache
}

func (n *neutral) Name() string { return n.p.Name() }
func (n *neutral) call(ctx context.Context, system, user string) (string, error) {
	r, e := n.p.Send(ctx, llm.Request{Model: n.model, System: []llm.SystemBlock{{Text: system}}, Messages: []llm.Message{{Role: "user", Content: []llm.ContentBlock{{Type: "text", Text: user}}}}, MaxTokens: 200})
	if e != nil {
		return "", e
	}
	var text strings.Builder
	for _, b := range r.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	return parseAndValidate(text.String())
}
func (n *neutral) Summarize(ctx context.Context, r Request) (string, error) {
	if got, ok := n.cache.Get(r); ok {
		return got, nil
	}
	got, err := n.call(ctx, buildSystemPrompt(), buildUserPrompt(r))
	if err == nil {
		n.cache.Put(r, got)
	}
	return got, err
}
func (n *neutral) SummarizeAnnotations(ctx context.Context, r AnnotationRequest) (string, error) {
	return n.call(ctx, annotationSystemPrompt(), clampAnnotationText(r.TrustedText))
}

// unavailable is what NewForProvider returns for a provider it has no
// key-based client for; every call errors, so the caller's deterministic
// fallback is used and the key is never sent to another vendor.
type unavailable struct{ provider string }

func (u unavailable) Name() string { return u.provider }

func (u unavailable) Summarize(context.Context, Request) (string, error) {
	return "", u.err()
}

func (u unavailable) SummarizeAnnotations(context.Context, AnnotationRequest) (string, error) {
	return "", u.err()
}

func (u unavailable) err() error {
	return fmt.Errorf("summarizer: no key-based summarizer for provider %q; build it with NewWithLLM", u.provider)
}
