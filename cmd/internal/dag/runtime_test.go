package dag

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

type fakeInbox struct {
	mu     sync.Mutex
	inputs []inbox.Input
	ch     chan inbox.Input
}

func newFakeInbox() *fakeInbox {
	return &fakeInbox{ch: make(chan inbox.Input, 16)}
}

func (f *fakeInbox) Submit(_ context.Context, in inbox.Input) error {
	f.mu.Lock()
	f.inputs = append(f.inputs, in)
	f.mu.Unlock()
	select {
	case f.ch <- in:
	default:
	}
	return nil
}

type funcExecutor struct {
	fn func(ctx context.Context, req NodeExecRequest) (NodeOutput, error)
}

func (f funcExecutor) Execute(ctx context.Context, req NodeExecRequest) (NodeOutput, error) {
	return f.fn(ctx, req)
}

func TestRuntimeAsyncExecutionDataFlowAndAutoApply(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	in := newFakeInbox()

	var mu sync.Mutex
	var gotUpstream string
	exec := funcExecutor{fn: func(_ context.Context, req NodeExecRequest) (NodeOutput, error) {
		switch req.Node.ID {
		case "audit":
			return NodeOutput{Summary: "found bug in auth.go"}, nil
		case "fix":
			mu.Lock()
			gotUpstream = req.UpstreamContext
			mu.Unlock()
			if err := os.WriteFile(filepath.Join(req.WorkDir, "auth.go"), []byte("package auth\n"), 0o644); err != nil {
				return NodeOutput{Error: err.Error()}, err
			}
			return NodeOutput{Summary: "fixed auth.go"}, nil
		default:
			return NodeOutput{}, errors.New("unexpected node")
		}
	}}

	rt := NewRuntime(ctx, RuntimeConfig{
		Workspace: repo,
		StateDir:  t.TempDir(),
		Inbox:     in,
		Executor:  exec,
	})
	defer rt.Close()

	snap, err := rt.Start(ctx, StartRequest{
		Name: "auth-fix",
		Nodes: []NodeSpec{
			{ID: "audit", Kind: KindAgent, Isolation: IsolationReadOnly, Prompt: "audit auth"},
			{ID: "fix", Kind: KindAgent, Isolation: IsolationWorktree, DependsOn: []string{"audit"}, Prompt: "fix auth"},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if snap.ID == "" {
		t.Fatalf("expected non-empty dag id")
	}

	final, err := rt.Wait(ctx, snap.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if final.Status != DAGCompleted {
		t.Fatalf("final status = %s, want completed (%+v)", final.Status, final)
	}
	if !final.Applied {
		t.Fatalf("expected Applied=true, apply_error=%q", final.ApplyError)
	}
	mu.Lock()
	upstream := gotUpstream
	mu.Unlock()
	if !strings.Contains(upstream, "found bug in auth.go") {
		t.Fatalf("downstream node did not receive upstream summary: %q", upstream)
	}
	// Verify auto-apply wrote auth.go into the main repo.
	data, err := os.ReadFile(filepath.Join(repo, "auth.go"))
	if err != nil || string(data) != "package auth\n" {
		t.Fatalf("auth.go not auto-applied: %q, %v", string(data), err)
	}
	// Verify supervisor inbox received a completion event.
	select {
	case ev := <-in.ch:
		if !strings.Contains(string(ev.Payload), "completed cleanly") {
			t.Fatalf("unexpected inbox payload: %s", string(ev.Payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for supervisor inbox event")
	}
}

func TestRuntimePauseRetryAndShellExecutor(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	in := newFakeInbox()

	rt := NewRuntime(ctx, RuntimeConfig{
		Workspace: dir,
		StateDir:  t.TempDir(),
		Shell:     "/bin/sh",
		Inbox:     in,
	})
	defer rt.Close()

	snap, err := rt.Start(ctx, StartRequest{
		Name: "shell-retry",
		Nodes: []NodeSpec{
			{ID: "step1", Kind: KindShell, Command: "exit 1"},
			{ID: "step2", Kind: KindShell, DependsOn: []string{"step1"}, Command: "echo ok"},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	failed, err := rt.Wait(ctx, snap.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if failed.Status != DAGFailed {
		t.Fatalf("status = %s, want failed", failed.Status)
	}

	// Retry step1 with a passing command; step2 should unblock and complete.
	if _, err := rt.Retry(snap.ID, "step1", "", "echo fixed"); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	done, err := rt.Wait(ctx, snap.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait after retry: %v", err)
	}
	if done.Status != DAGCompleted {
		t.Fatalf("status after retry = %s, want completed", done.Status)
	}
}

func TestShellExecutorReportsOutputWriteFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := (ShellExecutor{Shell: "/bin/sh"}).Execute(context.Background(), NodeExecRequest{
		Node:      NodeSpec{ID: "n", Kind: KindShell, Command: "echo hi"},
		WorkDir:   dir,
		OutputDir: filepath.Join(blocker, "child"),
	})
	if err == nil {
		t.Fatal("shell executor ignored a failed output write")
	}
}
