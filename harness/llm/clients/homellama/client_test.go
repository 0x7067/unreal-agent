package homellama

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func TestClientReplaysToolsAndReportsCachedTokens(t *testing.T) {
	bodies := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Error(err)
			return
		}
		if body["model"] != "qwen3.8-pi-cuda" || body["stream"] != true ||
			body["stream_options"].(map[string]any)["include_usage"] != true {
			t.Errorf("request fields = %#v", body)
		}
		for _, field := range []string{"cache_control", "prompt_cache_key", "prompt_cache_options"} {
			if _, ok := body[field]; ok {
				t.Errorf("server-managed cache received %s", field)
			}
		}
		messages := body["messages"].([]any)
		encoded, _ := json.Marshal(messages[:2], json.Deterministic(true))
		bodies <- string(encoded)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(messages) == 2 {
			fmt.Fprint(w, `data: {"id":"first","model":"qwen3.8-pi-cuda","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Count","arguments":"{\"n\":"}}]}}]}

data: {"id":"first","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"3}"}}]},"finish_reason":"tool_calls"}]}

data: {"id":"first","choices":[],"usage":{"prompt_tokens":40,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}}

data: [DONE]

`)
			return
		}
		assistant := messages[2].(map[string]any)
		call := assistant["tool_calls"].([]any)[0].(map[string]any)
		result := messages[3].(map[string]any)
		if call["id"] != "call_1" || call["function"].(map[string]any)["arguments"] != `{"n":3}` ||
			result["role"] != "tool" || result["tool_call_id"] != "call_1" || result["content"] != "three" {
			t.Errorf("tool history = %#v", messages[2:])
		}
		fmt.Fprint(w, `data: {"id":"second","model":"qwen3.8-pi-cuda","choices":[{"delta":{"content":"Three"},"finish_reason":"stop"}]}

data: {"id":"second","choices":[],"usage":{"prompt_tokens":60,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":40}}}

data: [DONE]

`)
	}))
	defer server.Close()
	client, err := NewClient("test-key", server.URL+"/v1", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	request := llm.Request{
		Model: llm.Model{ID: "qwen3.8-pi-cuda"},
		Input: []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleSystem, Text: strings.Repeat("Cache this prefix. ", 80)}},
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "Count to three"}},
		},
		Tools: []llm.Tool{{Type: llm.ToolFunction, Name: "Count", Parameters: map[string]any{"type": "object"}}},
	}
	first, err := client.Respond(t.Context(), request, llm.RequestOptions{CacheKey: "session"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Output) != 1 || first.Output[0].Data != (llm.ToolCall{CallID: "call_1", Name: "Count", Arguments: `{"n":3}`}) {
		t.Fatalf("unexpected tool call: %+v", first.Output)
	}
	request.Input = append(request.Input, first.Output...)
	request.Input = append(request.Input, llm.Item{Type: llm.ItemToolResult, Data: llm.ToolResult{
		CallID: "call_1", Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: "three"}},
	}})
	second, err := client.Respond(t.Context(), request, llm.RequestOptions{CacheKey: "session"})
	if err != nil {
		t.Fatal(err)
	}
	if second.Usage.InputTokens != 60 || second.Usage.CachedInputTokens != 40 || second.Usage.ByModel["qwen3.8-pi-cuda"].CachedInputTokens != 40 ||
		len(second.Output) != 1 || second.Output[0].Data != (llm.Message{Role: llm.RoleAssistant, Text: "Three"}) {
		t.Fatalf("response = %+v", second)
	}
	if first, second := <-bodies, <-bodies; first != second {
		t.Fatal("the replay changed the input prefix")
	}
}
