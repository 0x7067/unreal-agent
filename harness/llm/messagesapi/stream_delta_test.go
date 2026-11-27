package messagesapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

func TestMessagesStreamingEmitsDeltasToObserver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ""+
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n"+
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"Think \"}}\n\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"more\"}}\n\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig-1\"}}\n\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
			"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi \"}}\n\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"there\"}}\n\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":1}\n\n"+
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n"+
			"data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()

	remote := primitives.NewRemoteClientWithHTTPClient(server.Client())
	defer func() { _ = remote.Close() }()
	adapter, err := NewAdapter(remote, Config{Endpoint: server.URL + "/messages"})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var got []llm.StreamDelta
	ctx = llm.WithStreamObserver(ctx, func(delta llm.StreamDelta) {
		got = append(got, delta)
	})

	req := llm.Request{
		Model: llm.Model{ID: "claude-opus-5-5"},
		Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "hi"}}},
	}
	if _, err := adapter.Respond(ctx, req, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}

	want := []llm.StreamDelta{
		{Kind: llm.StreamDeltaReasoning, Text: "Think "},
		{Kind: llm.StreamDeltaReasoning, Text: "more"},
		{Kind: llm.StreamDeltaText, Text: "Hi "},
		{Kind: llm.StreamDeltaText, Text: "there"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("stream deltas = %#v, want %#v", got, want)
	}
}
