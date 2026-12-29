package runner

import (
	"encoding/json"
	"github.com/authzed/openagentprimitives/pkg/agent/llm"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestProviderStateSurvivesDurableReplay(t *testing.T) {
	raw := json.RawMessage(`{"type":"reasoning","id":"rs_test","encrypted_content":"opaque-test","summary":[]}`)
	in := []llm.ContentBlock{
		{Type: "provider_state", ProviderState: &llm.ProviderStateBlock{Provider: "openai", Format: "responses-v1", Data: raw}},
		{Type: "tool_use", ToolUse: &llm.ToolUseBlock{ID: "call_test", Name: "local_test", Input: json.RawMessage(`{}`)}},
	}
	stored := contentBlocksToMemory(in)
	encoded, err := json.Marshal(stored)
	require.NoError(t, err)
	var loaded []memory.ContentBlock
	require.NoError(t, json.Unmarshal(encoded, &loaded))
	require.Equal(t, in, contentBlocksFromMemory(loaded))
	raw[0] = 'X'
	require.Equal(t, byte('{'), stored[0].ProviderState.Data[0], "memory must not alias provider response buffers")
	restored := contentBlocksFromMemory(loaded)
	restored[0].ProviderState.Data[0] = 'X'
	require.Equal(t, byte('{'), loaded[0].ProviderState.Data[0], "provider cannot mutate stored transcript state")
}

func TestOldContentBlockEncodingUnaffected(t *testing.T) {
	encoded, err := json.Marshal(memory.ContentBlock{Type: "text", Text: "hello"})
	require.NoError(t, err)
	require.Equal(t, `{"type":"text","text":"hello"}`, string(encoded))
}
