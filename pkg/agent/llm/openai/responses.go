package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	oa "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"

	"github.com/authzed/openagentprimitives/pkg/agent/llm"
)

const maxResponsesProgressBytes = 8 << 20
const maxResponsesProgressEvents = 16 << 10
const maxResponsesStreamEvents = 64 << 10
const maxResponsesCalls = 256

func (p *Provider) sendResponses(ctx context.Context, req llm.Request) (llm.Response, error) {
	input, tools, err := responsesInput(req)
	if err != nil {
		return llm.Response{}, err
	}
	params := responses.ResponseNewParams{Store: oa.Bool(false)}
	opts := []option.RequestOption{
		responsesSSEOption(),
		option.WithJSONSet("model", req.Model),
		option.WithJSONSet("include", []string{"reasoning.encrypted_content"}),
		option.WithJSONSet("input", input),
	}
	if len(req.AccessPrograms) != 0 {
		opts = append(opts, option.WithJSONSet("access_programs", req.AccessPrograms))
	}
	if len(tools) > 0 {
		opts = append(opts, option.WithJSONSet("tools", tools))
	}
	if req.MaxTokens > 0 {
		params.MaxOutputTokens = oa.Int(int64(req.MaxTokens))
	}
	if req.UserID != "" {
		params.SafetyIdentifier = oa.String(req.UserID)
	}
	if len(req.System) > 0 {
		system := make([]string, len(req.System))
		for i, block := range req.System {
			system[i] = block.Text
		}
		params.Instructions = oa.String(strings.Join(system, "\n\n"))
	}
	stream := p.client.Responses.NewStreaming(ctx, params, opts...)
	defer stream.Close()
	// A completed response is the authoritative accumulator. Deltas are only
	// progress and never make a tool dispatchable before terminal validation.
	var final *responses.Response
	type callIdentity struct{ id, name string }
	calls := map[int64]callIdentity{}
	var progress []llm.StreamEvent
	var progressBytes, streamEvents int
	queueProgress := func(event llm.StreamEvent) {
		if req.OnEvent != nil {
			progressBytes += len(event.Text) + len(event.JSONFragment) + len(event.ToolUseID) + len(event.ToolName)
			progress = append(progress, event)
		}
	}
	emit := func(event llm.StreamEvent) {
		if req.OnEvent != nil {
			req.OnEvent(event)
		}
	}
	for stream.Next() {
		streamEvents++
		if streamEvents > maxResponsesStreamEvents {
			return llm.Response{}, fmt.Errorf("openai responses: stream event limit exceeded")
		}
		event := stream.Current()
		if final != nil {
			return llm.Response{}, fmt.Errorf("openai responses: event after terminal response")
		}
		switch event.Type {
		case "response.output_text.delta":
			queueProgress(llm.StreamEvent{Type: llm.StreamEventTextDelta, BlockIndex: int(event.OutputIndex), Text: event.Delta})
		case "response.refusal.delta":
			queueProgress(llm.StreamEvent{Type: llm.StreamEventTextDelta, BlockIndex: int(event.OutputIndex), Text: event.Delta})
		case "response.output_item.added":
			if event.Item.Type == "function_call" {
				calls[event.OutputIndex] = callIdentity{id: event.Item.CallID, name: event.Item.Name}
				queueProgress(llm.StreamEvent{Type: llm.StreamEventToolUseStart, BlockIndex: int(event.OutputIndex), ToolUseID: event.Item.CallID, ToolName: event.Item.Name})
			}
		case "response.function_call_arguments.delta":
			call, ok := calls[event.OutputIndex]
			if !ok {
				return llm.Response{}, fmt.Errorf("openai responses: function arguments without a matching call")
			}
			queueProgress(llm.StreamEvent{Type: llm.StreamEventToolUseDeltaArgs, BlockIndex: int(event.OutputIndex), ToolUseID: call.id, ToolName: call.name, JSONFragment: event.Delta})
		case "response.output_item.done":
			if event.Item.Type == "function_call" {
				queueProgress(llm.StreamEvent{Type: llm.StreamEventToolUseStop, BlockIndex: int(event.OutputIndex), ToolUseID: event.Item.CallID, ToolName: event.Item.Name})
			}
		case "response.completed":
			response := event.Response
			final = &response
		case "response.failed":
			return llm.Response{}, fmt.Errorf("openai responses: response failed (%s)", event.Response.Error.Code)
		case "response.incomplete":
			response := event.Response
			final = &response
		case "error":
			return llm.Response{}, fmt.Errorf("openai responses: stream error")
		}
		if len(progress) > maxResponsesProgressEvents || progressBytes > maxResponsesProgressBytes || len(calls) > maxResponsesCalls {
			return llm.Response{}, fmt.Errorf("openai responses: buffered progress limit exceeded")
		}
	}
	if err := stream.Err(); err != nil {
		return llm.Response{}, fmt.Errorf("openai responses: stream: %w", err)
	}
	if final == nil {
		return llm.Response{}, fmt.Errorf("openai responses: stream ended without a completed response")
	}
	var response llm.Response
	if final.Status == "incomplete" {
		response, err = responsesIncomplete(*final)
	} else if final.Status == "completed" && !confirmsAccessPrograms(*final, req.AccessPrograms) {
		// Preserve billed usage, but never dispatch output generated under an
		// unexpected or unconfirmed access program. The runner accounts then
		// fails on this terminal stop reason.
		var usage llm.Usage
		usage, err = responsesUsage(final.Usage)
		response = llm.Response{Model: final.Model, Usage: usage, StopReason: "provider_access_mismatch"}
	} else {
		response, err = responsesOutput(*final)
	}
	if err != nil {
		return llm.Response{}, err
	}
	// Even display-only deltas must not escape before the terminal program
	// confirmation. Incomplete, refused or unconfirmed turns publish no
	// content/tool progress; known usage and the failure stop remain visible.
	if final.Status == "completed" && response.StopReason != "provider_access_mismatch" && response.StopReason != "refusal" {
		for _, event := range progress {
			emit(event)
		}
	}
	emit(llm.StreamEvent{Type: llm.StreamEventUsage, Usage: &response.Usage})
	emit(llm.StreamEvent{Type: llm.StreamEventStop, StopReason: response.StopReason})
	return response, nil
}

func responsesInput(req llm.Request) ([]any, []any, error) {
	input := make([]any, 0, len(req.Messages))
	tools := make([]any, 0, len(req.Tools))
	seenCalls := map[string]bool{}
	for _, msg := range req.Messages {
		if msg.Role != "user" && msg.Role != "assistant" {
			return nil, nil, fmt.Errorf("openai responses: unsupported role %q", msg.Role)
		}
		for _, block := range msg.Content {
			switch block.Type {
			case "text":
				if msg.Role == "assistant" {
					// Use the easy-input string form for assistant history. The API
					// treats typed assistant content as output_text/refusal, not
					// input_text; no provider message IDs need to be invented.
					input = append(input, map[string]any{"role": "assistant", "content": block.Text})
				} else {
					input = append(input, map[string]any{"type": "message", "role": msg.Role, "content": []any{map[string]any{"type": "input_text", "text": block.Text}}})
				}
			case "tool_use":
				if msg.Role != "assistant" || block.ToolUse == nil || block.ToolUse.ID == "" || block.ToolUse.Name == "" || !validArguments(block.ToolUse.Input) {
					return nil, nil, fmt.Errorf("openai responses: malformed assistant function call")
				}
				if seenCalls[block.ToolUse.ID] {
					return nil, nil, fmt.Errorf("openai responses: duplicate function call ID")
				}
				seenCalls[block.ToolUse.ID] = true
				input = append(input, map[string]any{"type": "function_call", "call_id": block.ToolUse.ID, "name": block.ToolUse.Name, "arguments": string(block.ToolUse.Input)})
			case "tool_result":
				if msg.Role != "user" || block.ToolResult == nil || !seenCalls[block.ToolResult.ToolUseID] {
					return nil, nil, fmt.Errorf("openai responses: function result has no preceding call")
				}
				content := block.ToolResult.Content
				if block.ToolResult.IsError {
					content = "Tool execution failed:\n" + content
				}
				input = append(input, map[string]any{"type": "function_call_output", "call_id": block.ToolResult.ToolUseID, "output": content})
			case "provider_state":
				if msg.Role != "assistant" || block.ProviderState == nil || block.ProviderState.Provider != "openai" || block.ProviderState.Format != "responses-v1" {
					return nil, nil, fmt.Errorf("openai responses: unsupported provider state")
				}
				state, err := reasoningState(block.ProviderState.Data)
				if err != nil {
					return nil, nil, err
				}
				input = append(input, state)
			default:
				return nil, nil, fmt.Errorf("openai responses: unsupported content block type %q", block.Type)
			}
		}
	}
	for _, tool := range req.Tools {
		if tool.ServerType != "" {
			return nil, nil, fmt.Errorf("openai responses: hosted/server tools are unsupported")
		}
		var schema map[string]any
		if tool.Name == "" || json.Unmarshal(tool.InputSchema, &schema) != nil || schema == nil {
			return nil, nil, fmt.Errorf("openai responses: invalid function tool schema")
		}
		tools = append(tools, map[string]any{"type": "function", "name": tool.Name, "description": tool.Description, "parameters": schema, "strict": false})
	}
	return input, tools, nil
}

func validArguments(raw []byte) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal(raw, &object) == nil && object != nil
}

// Only encrypted reasoning state crosses turns. Do not turn reasoning into
// model-visible prose or replay arbitrary provider output as a wire input.
func reasoningState(raw []byte) (map[string]any, error) {
	var item struct {
		ID               string `json:"id"`
		Type             string `json:"type"`
		EncryptedContent string `json:"encrypted_content"`
	}
	if json.Unmarshal(raw, &item) != nil || item.ID == "" || item.Type != "reasoning" || item.EncryptedContent == "" {
		return nil, fmt.Errorf("openai responses: missing encrypted reasoning continuation")
	}
	return map[string]any{"id": item.ID, "type": "reasoning", "encrypted_content": item.EncryptedContent, "summary": []any{}}, nil
}

func responsesOutput(response responses.Response) (llm.Response, error) {
	if response.Status != "completed" {
		return llm.Response{}, fmt.Errorf("openai responses: non-completed terminal response")
	}
	result := llm.Response{Model: response.Model, StopReason: "end_turn"}
	var err error
	result.Usage, err = responsesUsage(response.Usage)
	if err != nil {
		return llm.Response{}, err
	}
	seen := map[string]bool{}
	visible := false
	refused := false
	for _, item := range response.Output {
		switch item.Type {
		case "reasoning":
			state, err := reasoningState([]byte(item.RawJSON()))
			if err != nil {
				return llm.Response{}, err
			}
			raw, err := json.Marshal(state)
			if err != nil {
				return llm.Response{}, fmt.Errorf("openai responses: encode reasoning state: %w", err)
			}
			result.Content = append(result.Content, llm.ContentBlock{Type: "provider_state", ProviderState: &llm.ProviderStateBlock{Provider: "openai", Format: "responses-v1", Data: raw}})
		case "message":
			if item.Role != "assistant" {
				return llm.Response{}, fmt.Errorf("openai responses: unexpected output role")
			}
			var text strings.Builder
			for _, part := range item.Content {
				switch part.Type {
				case "output_text":
					text.WriteString(part.Text)
				case "refusal":
					refused = true
					text.WriteString(part.Refusal)
				default:
					return llm.Response{}, fmt.Errorf("openai responses: unsupported output content %q", part.Type)
				}
			}
			if text.Len() > 0 {
				result.Content = append(result.Content, llm.ContentBlock{Type: "text", Text: text.String()})
				visible = true
			}
		case "function_call":
			call := item.AsFunctionCall()
			if call.CallID == "" || call.Name == "" || !validArguments([]byte(call.Arguments)) || seen[call.CallID] {
				return llm.Response{}, fmt.Errorf("openai responses: malformed function call output")
			}
			seen[call.CallID] = true
			result.Content = append(result.Content, llm.ContentBlock{Type: "tool_use", ToolUse: &llm.ToolUseBlock{ID: call.CallID, Name: call.Name, Input: json.RawMessage(call.Arguments)}})
			result.StopReason = "tool_use"
			visible = true
		default:
			return llm.Response{}, fmt.Errorf("openai responses: unsupported output item %q", item.Type)
		}
	}
	if !visible && !refused {
		return llm.Response{}, fmt.Errorf("openai responses: completed response had no text or function calls")
	}
	// Refusal is terminal for the entire turn, even if a later item contains
	// a function call. The runner uses this reason to suppress all dispatch.
	if refused {
		result.StopReason = "refusal"
	}
	return result, nil
}

func responsesUsage(usage responses.ResponseUsage) (llm.Usage, error) {
	result := llm.Usage{InputTokens: usage.InputTokens - usage.InputTokensDetails.CachedTokens, CacheReadTokens: usage.InputTokensDetails.CachedTokens, OutputTokens: usage.OutputTokens}
	if result.InputTokens < 0 || result.CacheReadTokens < 0 || result.OutputTokens < 0 {
		return llm.Usage{}, fmt.Errorf("openai responses: invalid token usage")
	}
	return result, nil
}

// Terminal incomplete responses still incurred usage. Preserve it so the
// runner can account for the turn, but never make partial output dispatchable.
func responsesIncomplete(response responses.Response) (llm.Response, error) {
	usage, err := responsesUsage(response.Usage)
	if err != nil {
		return llm.Response{}, err
	}
	result := llm.Response{Model: response.Model, Usage: usage, StopReason: "provider_incomplete"}
	switch response.IncompleteDetails.Reason {
	case "max_output_tokens":
		result.StopReason = "max_tokens"
	case "content_filter":
		result.StopReason = "refusal"
	}
	return result, nil
}

// The pinned SDK predates access_programs. Its raw response retains fields
// unknown to the generated struct; require the API's actual program echo.

func confirmsAccessPrograms(response responses.Response, requested map[string]string) bool {
	if len(requested) == 0 {
		return true
	}
	var result struct {
		AccessPrograms map[string]string `json:"access_programs"`
	}
	if json.Unmarshal([]byte(response.RawJSON()), &result) != nil || len(result.AccessPrograms) != len(requested) {
		return false
	}
	for name, value := range requested {
		if result.AccessPrograms[name] != value {
			return false
		}
	}
	return true
}
