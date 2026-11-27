package llm

import (
	"context"
	"slices"
	"testing"
)

func TestStreamObserverContext(t *testing.T) {
	// Nil/empty cases should be safe no-ops.
	EmitStreamDelta(context.Background(), StreamDelta{Kind: StreamDeltaText, Text: "ignored"})

	var got []StreamDelta
	ctx := WithStreamObserver(t.Context(), func(d StreamDelta) {
		got = append(got, d)
	})
	EmitStreamDelta(ctx, StreamDelta{Kind: StreamDeltaReasoning, Text: "think"})
	EmitStreamDelta(ctx, StreamDelta{Kind: StreamDeltaText, Text: ""})
	EmitStreamDelta(ctx, StreamDelta{Kind: StreamDeltaText, Text: "hello"})

	want := []StreamDelta{
		{Kind: StreamDeltaReasoning, Text: "think"},
		{Kind: StreamDeltaText, Text: "hello"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("deltas = %#v, want %#v", got, want)
	}
}
