package responsesapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func TestResponsesStreamingEmitsDeltasToObserver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"Plan \"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"step\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hel\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"lo\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":"+completedResponse+"}\n\n")
	}))
	defer server.Close()

	adapter := newTestAdapterWithConfig(t, Config{Endpoint: server.URL})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var got []llm.StreamDelta
	ctx = llm.WithStreamObserver(ctx, func(delta llm.StreamDelta) {
		got = append(got, delta)
	})

	if _, err := adapter.Respond(ctx, validRequest(), llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}

	want := []llm.StreamDelta{
		{Kind: llm.StreamDeltaReasoning, Text: "Plan "},
		{Kind: llm.StreamDeltaReasoning, Text: "step"},
		{Kind: llm.StreamDeltaText, Text: "Hel"},
		{Kind: llm.StreamDeltaText, Text: "lo"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("stream deltas = %#v, want %#v", got, want)
	}
}
