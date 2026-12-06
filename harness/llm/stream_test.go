package llm

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// TestProductionStreamObserversKeepCallerContext fails when production code
// calls observeWithContext with context.Background. That call compiles and
// then drops live deltas, because EmitStreamDelta only delivers to an observer
// stored on the request context.
func TestProductionStreamObserversKeepCallerContext(t *testing.T) {
	root := moduleRoot(t)
	var hits []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor":
				return filepath.SkipDir
			default:
				return nil
			}
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		compact := strings.Join(strings.Fields(string(data)), "")
		if !strings.Contains(compact, "observeWithContext(context.Background()") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		hits = append(hits, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > 0 {
		t.Fatalf("observeWithContext(context.Background()) drops the caller context, so live stream deltas never reach the observer; pass the request context:\n%s", strings.Join(hits, "\n"))
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test")
		}
		dir = parent
	}
}
