package runner_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	llmfake "github.com/authzed/openagentprimitives/pkg/agent/llm/fake"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoopForwardsResponsesProfile(t *testing.T) {
	response := llm.Response{Content: []llm.ContentBlock{{Type: "tool_use", ToolUse: &llm.ToolUseBlock{ID: "tu_test", Name: "agent_work_complete", Input: json.RawMessage(`{"summary":"done"}`)}}}, StopReason: "tool_use", Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}
	loop, provider, _, _ := newLoopFixture(t, []llmfake.Step{{Resp: response}})
	loop.UseResponses = true
	loop.AccessPrograms = map[string]string{"tier": "approved-profile"}
	require.NoError(t, loop.Run(memory.WithSystemApproval(context.Background(), "test")))
	requests := provider.Requests()
	require.Len(t, requests, 1)
	assert.True(t, requests[0].UseResponses)
	assert.Equal(t, map[string]string{"tier": "approved-profile"}, requests[0].AccessPrograms)
}
