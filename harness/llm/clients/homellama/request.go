package homellama

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

type chatMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Calls      []chatCall `json:"tool_calls,omitempty"`
}

type chatCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function callFunction `json:"function"`
}

type callFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

func encodeRequest(request llm.Request) ([]byte, error) {
	messages := make([]chatMessage, 0, len(request.Input))
	for index, item := range request.Input {
		switch item.Type {
		case llm.ItemMessage:
			message, ok := item.Data.(llm.Message)
			if !ok {
				return nil, fmt.Errorf("input item %d has invalid message data", index)
			}
			messages = append(messages, chatMessage{Role: string(message.Role), Content: new(message.Text)})
		case llm.ItemToolCall:
			call, ok := item.Data.(llm.ToolCall)
			if !ok {
				return nil, fmt.Errorf("input item %d has invalid tool call data", index)
			}
			if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" {
				messages = append(messages, chatMessage{Role: "assistant"})
			}
			message := &messages[len(messages)-1]
			message.Calls = append(message.Calls, chatCall{ID: call.CallID, Type: "function",
				Function: callFunction{Name: call.Name, Arguments: call.Arguments}})
		case llm.ItemToolResult:
			result, ok := item.Data.(llm.ToolResult)
			if !ok {
				return nil, fmt.Errorf("input item %d has invalid tool result data", index)
			}
			var parts []string
			for _, output := range result.Output {
				switch output.Kind {
				case llm.ToolResultText:
					parts = append(parts, output.Value)
				case llm.ToolResultImage:
					parts = append(parts, "[Image unavailable: this model accepts text only.]")
				}
			}
			messages = append(messages, chatMessage{Role: "tool", ToolCallID: result.CallID,
				Content: new(strings.Join(parts, "\n"))})
		case llm.ItemProvider:
			// This text-only provider does not replay private reasoning from other APIs.
		default:
			return nil, fmt.Errorf("input item %d has unsupported type %q", index, item.Type)
		}
	}

	tools := make([]chatTool, 0, len(request.Tools))
	for _, tool := range request.Tools {
		if tool.Type != llm.ToolFunction {
			return nil, fmt.Errorf("unsupported home-llama tool type %q", tool.Type)
		}
		tools = append(tools, chatTool{Type: "function", Function: toolFunction{
			Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters,
		}})
	}
	body := struct {
		Model       string          `json:"model"`
		Messages    []chatMessage   `json:"messages"`
		Tools       []chatTool      `json:"tools,omitempty"`
		MaxTokens   *int64          `json:"max_tokens,omitempty"`
		Stream      bool            `json:"stream"`
		Options     map[string]bool `json:"stream_options"`
		ChatOptions map[string]bool `json:"chat_template_kwargs"`
	}{
		Model: request.Model.ID, Messages: messages, Tools: tools, MaxTokens: request.Model.MaxOutputTokens,
		Stream: true, Options: map[string]bool{"include_usage": true},
		ChatOptions: map[string]bool{"enable_thinking": false},
	}
	// The server tokenizes the serialized tool schemas alongside the messages.
	// Stable map ordering keeps that prefix reusable across turns.
	return json.Marshal(body, json.Deterministic(true))
}
