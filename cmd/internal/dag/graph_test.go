package dag

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGraphValidationAndLayers(t *testing.T) {
	now := time.Unix(1000, 0)
	g, err := NewGraph("dag-1", "refactor", []NodeSpec{
		{ID: "a", Kind: KindAgent, Prompt: "audit auth"},
		{ID: "b", Kind: KindAgent, Prompt: "audit billing"},
		{ID: "c", Kind: KindAgent, Isolation: IsolationWorktree, DependsOn: []string{"a", "b"}, Prompt: "implement"},
		{ID: "d", Kind: KindShell, Isolation: IsolationWorktree, DependsOn: []string{"c"}, Command: "go test ./..."},
	}, 2, true, now)
	if err != nil {
		t.Fatalf("NewGraph: %v", err)
	}
	layers := g.TopologicalLayers()
	want := [][]string{{"a", "b"}, {"c"}, {"d"}}
	if len(layers) != len(want) {
		t.Fatalf("layers = %v, want %v", layers, want)
	}
	for i := range want {
		if !slices.Equal(layers[i], want[i]) {
			t.Fatalf("layer %d = %v, want %v", i, layers[i], want[i])
		}
	}
	ready := g.ReadyNodes()
	if !slices.Equal(ready, []string{"a", "b"}) {
		t.Fatalf("ready = %v, want [a b]", ready)
	}
}

func TestGraphRejectsCyclesAndBadSpecs(t *testing.T) {
	now := time.Unix(1000, 0)
	cases := []struct {
		name  string
		specs []NodeSpec
	}{
		{"empty", nil},
		{"self-cycle", []NodeSpec{{ID: "a", Kind: KindShell, Command: "true", DependsOn: []string{"a"}}}},
		{"two-cycle", []NodeSpec{
			{ID: "a", Kind: KindShell, Command: "true", DependsOn: []string{"b"}},
			{ID: "b", Kind: KindShell, Command: "true", DependsOn: []string{"a"}},
		}},
		{"missing-dep", []NodeSpec{{ID: "a", Kind: KindShell, Command: "true", DependsOn: []string{"nope"}}}},
		{"agent-no-prompt", []NodeSpec{{ID: "a", Kind: KindAgent}}},
		{"shell-no-cmd", []NodeSpec{{ID: "a", Kind: KindShell}}},
		{"bad-isolation", []NodeSpec{{ID: "a", Kind: KindShell, Command: "true", Isolation: "bogus"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewGraph("dag-1", "test", tc.specs, 2, true, now); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestGraphFailSkipRetryAndAmend(t *testing.T) {
	now := time.Unix(1000, 0)
	g, err := NewGraph("dag-1", "pipeline", []NodeSpec{
		{ID: "a", Kind: KindAgent, Isolation: IsolationWorktree, Prompt: "edit a"},
		{ID: "b", Kind: KindShell, Isolation: IsolationWorktree, DependsOn: []string{"a"}, Command: "go test"},
	}, 2, true, now)
	if err != nil {
		t.Fatalf("NewGraph: %v", err)
	}
	if err := g.StartNode("a", "/tmp/wt-a", now); err != nil {
		t.Fatalf("StartNode: %v", err)
	}
	if err := g.FailNode("a", NodeOutput{Error: "compile failed"}, now.Add(time.Second)); err != nil {
		t.Fatalf("FailNode: %v", err)
	}
	if g.Status != DAGFailed {
		t.Fatalf("status = %s, want failed", g.Status)
	}
	nb, _ := g.Node("b")
	if nb.Status != StatusSkipped {
		t.Fatalf("node b status = %s, want skipped", nb.Status)
	}

	// Retry node a with updated prompt should unblock b back to pending.
	if err := g.Retry("a", "edit a carefully", "", now.Add(2*time.Second)); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if g.Status != DAGRunning {
		t.Fatalf("status after retry = %s, want running", g.Status)
	}
	na, _ := g.Node("a")
	nb, _ = g.Node("b")
	if na.Status != StatusPending || na.Spec.Prompt != "edit a carefully" {
		t.Fatalf("unexpected node a after retry: %+v", na)
	}
	if nb.Status != StatusPending {
		t.Fatalf("node b after retry = %s, want pending", nb.Status)
	}

	// Complete a and amend graph to add c depending on b.
	if err := g.StartNode("a", "/tmp/wt-a", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := g.CompleteNode("a", NodeOutput{Summary: "edited a", Commit: "sha-a"}, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := g.Amend([]NodeSpec{
		{ID: "c", Kind: KindShell, DependsOn: []string{"b"}, Command: "echo done"},
	}, now.Add(5*time.Second)); err != nil {
		t.Fatalf("Amend add: %v", err)
	}
	// Cannot amend completed node a.
	if err := g.Amend([]NodeSpec{
		{ID: "a", Kind: KindAgent, Prompt: "mutate completed"},
	}, now.Add(6*time.Second)); err == nil {
		t.Fatalf("expected error amending completed node")
	}

	// Upstream context for b includes a's summary and commit.
	ctxText := g.FormatUpstreamContext("b")
	if !strings.Contains(ctxText, "edited a") || !strings.Contains(ctxText, "sha-a") {
		t.Fatalf("unexpected upstream context: %s", ctxText)
	}
}

func TestGraphCancelCascadesAndTerminalCommits(t *testing.T) {
	now := time.Unix(1000, 0)
	g, err := NewGraph("dag-1", "fan", []NodeSpec{
		{ID: "a", Kind: KindAgent, Isolation: IsolationWorktree, Prompt: "a"},
		{ID: "b", Kind: KindAgent, Isolation: IsolationWorktree, DependsOn: []string{"a"}, Prompt: "b"},
		{ID: "c", Kind: KindAgent, Isolation: IsolationWorktree, Prompt: "c"},
	}, 4, true, now)
	if err != nil {
		t.Fatalf("NewGraph: %v", err)
	}
	if err := g.StartNode("a", "", now); err != nil {
		t.Fatal(err)
	}
	if err := g.StartNode("c", "", now); err != nil {
		t.Fatal(err)
	}
	if err := g.CompleteNode("a", NodeOutput{Commit: "sha-a"}, now); err != nil {
		t.Fatal(err)
	}
	if err := g.StartNode("b", "", now); err != nil {
		t.Fatal(err)
	}
	if err := g.CompleteNode("b", NodeOutput{Commit: "sha-b"}, now); err != nil {
		t.Fatal(err)
	}

	stopped, err := g.CancelNode("c", "user canceled", now)
	if err != nil {
		t.Fatalf("CancelNode: %v", err)
	}
	if !slices.Equal(stopped, []string{"c"}) {
		t.Fatalf("stopped = %v, want [c]", stopped)
	}
	// Terminal worktree commits should only include sha-b (not sha-a which has child b).
	commits := g.TerminalWorktreeCommits()
	if !slices.Equal(commits, []string{"sha-b"}) {
		t.Fatalf("terminal commits = %v, want [sha-b]", commits)
	}
}
