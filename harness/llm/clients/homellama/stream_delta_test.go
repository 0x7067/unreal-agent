package homellama

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func TestHomeLlamaStreamingEmitsDeltasToObserver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ""+
			"data: {\"id\":\"c1\",\"model\":\"qwen3.8-pi-cuda\",\"choices\":[{\"delta\":{\"content\":\"One \"}}]}\n\n"+
			"data: {\"id\":\"c1\",\"model\":\"qwen3.8-pi-cuda\",\"choices\":[{\"delta\":{\"content\":\"two\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n"+
			"data: [DONE]\n\n")
	}))
	defer server.Close()

	client, err := NewClient("test-key", server.URL+"/v1", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var got []llm.StreamDelta
	ctx = llm.WithStreamObserver(ctx, func(delta llm.StreamDelta) {
		got = append(got, delta)
	})

	req := llm.Request{
		Model: llm.Model{ID: "qwen3.8-pi-cuda"},
		Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "count"}}},
	}
	if _, err := client.Respond(ctx, req, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}

	want := []llm.StreamDelta{
		{Kind: llm.StreamDeltaText, Text: "One "},
		{Kind: llm.StreamDeltaText, Text: "two"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("stream deltas = %#v, want %#v", got, want)
	}
}
