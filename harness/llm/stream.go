package llm

import "context"

type StreamDeltaKind string

const (
	StreamDeltaText      StreamDeltaKind = "text"
	StreamDeltaReasoning StreamDeltaKind = "reasoning"
)

type StreamDelta struct {
	Kind StreamDeltaKind
	Text string
}

type StreamObserver func(StreamDelta)

type streamObserverContextKey struct{}

// WithStreamObserver returns a derived context carrying an optional incremental
// delta callback for streaming LLM adapters.
func WithStreamObserver(ctx context.Context, observer StreamObserver) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, streamObserverContextKey{}, observer)
}

// EmitStreamDelta forwards a non-empty delta to any stream observer attached to ctx.
func EmitStreamDelta(ctx context.Context, delta StreamDelta) {
	if ctx == nil || delta.Text == "" {
		return
	}
	observer, ok := ctx.Value(streamObserverContextKey{}).(StreamObserver)
	if !ok || observer == nil {
		return
	}
	observer(delta)
}
