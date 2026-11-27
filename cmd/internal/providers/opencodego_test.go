package providers_test

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/providers"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func TestOpenCodeGoUsesResponsesWithSessionRouting(t *testing.T) {
	provider, err := providers.Find(providers.Default(), "opencode-go")
	if err != nil {
		t.Fatal(err)
	}
	if provider.BaseURL != "https://opencode.ai/inference/go/openai/v1" || provider.DefaultModel != "gpt-6-luna" {
		t.Fatalf("unexpected OpenCode Go defaults: %+v", provider)
	}
	getenv := func(name string) string {
		if name == "OPENCODE_API_KEY" {
			return "test-key"
		}
		return ""
	}
	key, err := provider.APIKey(getenv)
	if err != nil {
		t.Fatal(err)
	}

	sessions := make(chan string, 5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/openai/v1/responses" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("authorization = %q", got)
		}
		if got := r.UserAgent(); got != "unreal-agent" {
			t.Errorf("user agent = %q", got)
		}
		sessions <- r.Header.Get("x-opencode-session")
		var body struct {
			Model    string `json:"model"`
			CacheKey string `json:"prompt_cache_key"`
			Stream   bool   `json:"stream"`
			Store    *bool  `json:"store"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Error(err)
		}
		if body.CacheKey != r.Header.Get("x-opencode-session") {
			t.Errorf("cache key = %q, session header = %q", body.CacheKey, r.Header.Get("x-opencode-session"))
		}
		if body.Model != "glm-5.3" || !body.Stream || body.Store == nil || *body.Store {
			t.Errorf("body = %+v", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r","status":"completed","output":[{"id":"msg-1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"OpenCode Go response"}]}]}}`+"\n\n")
	}))
	defer server.Close()
	client, err := provider.NewClient(key, server.URL+"/openai/v1", 1, getenv)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	request := llm.Request{
		Model: llm.Model{ID: "glm-5.3"},
		Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "Hello"}}},
	}
	var sessionIDs []string
	for _, session := range []string{"conversation-a", "conversation-a", "conversation-b", "", ""} {
		response, err := client.Respond(t.Context(), request, llm.RequestOptions{CacheKey: session})
		if err != nil {
			t.Fatal(err)
		}
		if len(response.Output) != 1 {
			t.Fatalf("output = %+v", response.Output)
		}
		if message, ok := response.Output[0].Data.(llm.Message); !ok || message.Text != "OpenCode Go response" {
			t.Fatalf("output = %+v", response.Output)
		}
		id := <-sessions
		if id == "" {
			t.Fatal("missing OpenCode session header")
		}
		sessionIDs = append(sessionIDs, id)
	}
	if sessionIDs[0] != sessionIDs[1] || sessionIDs[0] == sessionIDs[2] || sessionIDs[3] == sessionIDs[4] {
		t.Fatalf("incorrect OpenCode session routing: %v", sessionIDs)
	}
}
