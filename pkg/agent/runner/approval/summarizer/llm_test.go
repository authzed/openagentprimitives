package summarizer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	"github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
)

func TestNewWithLLM_SummarizeUsesTheGivenProviderAndCaches(t *testing.T) {
	p := fake.New([]fake.Step{{Resp: llm.Response{Content: []llm.ContentBlock{{Type: "text", Text: `{"summary": "Search contacts for Jane"}`}}}}})
	s := NewWithLLM(p, "account-model")
	req := Request{Tool: "search_contacts"}
	got, err := s.Summarize(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "Search contacts for Jane", got)

	again, err := s.Summarize(context.Background(), req)
	require.NoError(t, err, "a repeat is served from the cache, not a second scripted call")
	assert.Equal(t, got, again)

	reqs := p.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "account-model", reqs[0].Model)
	assert.Empty(t, reqs[0].Tools)
	assert.Len(t, reqs[0].Messages, 1, "isolated: one user message, no history")
}

func TestUnavailable_ErrorsSoTheCallerFallsBack(t *testing.T) {
	s := NewForProvider("chatgpt", "access-token")
	_, err := s.Summarize(context.Background(), Request{Tool: "x"})
	assert.Error(t, err)
	_, err = s.SummarizeAnnotations(context.Background(), AnnotationRequest{TrustedText: "x"})
	assert.Error(t, err)
}
