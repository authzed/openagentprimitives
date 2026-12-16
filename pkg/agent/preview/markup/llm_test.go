package markup

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	"github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
)

func TestNewWithLLM_SendsAnIsolatedRequestThroughTheGivenProvider(t *testing.T) {
	p := fake.New([]fake.Step{{Resp: llm.Response{Content: []llm.ContentBlock{{Type: "text", Text: "```html\n<div class=\"card\">x</div>\n```"}}}}})
	got, err := NewWithLLM(p, "account-model").Generate(context.Background(), "a card")
	require.NoError(t, err)
	assert.Equal(t, `<div class="card">x</div>`, got, "fences stripped, trimmed")

	reqs := p.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "account-model", reqs[0].Model)
	assert.Empty(t, reqs[0].Tools, "the markup call never carries tools")
	require.Len(t, reqs[0].Messages, 1, "only the instruction; no history")
	assert.Equal(t, "a card", reqs[0].Messages[0].Content[0].Text)
	require.Len(t, reqs[0].System, 1)
	assert.Equal(t, buildSystemPrompt(), reqs[0].System[0].Text)
}

func TestNewWithLLM_ProviderErrorAndEmptyOutputAreErrors(t *testing.T) {
	cases := []struct {
		name string
		step fake.Step
	}{
		{name: "provider error: returned, not swallowed", step: fake.Step{Err: fake.ErrInjected}},
		{name: "no text content: error", step: fake.Step{Resp: llm.Response{Content: []llm.ContentBlock{{Type: "text", Text: "```"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewWithLLM(fake.New([]fake.Step{tc.step}), "m").Generate(context.Background(), "x")
			assert.Error(t, err)
		})
	}
}

func TestUnavailable_GenerateErrors(t *testing.T) {
	_, err := NewForProvider("chatgpt", "access-token").Generate(context.Background(), "x")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "access-token", "the credential never appears in an error")
}
