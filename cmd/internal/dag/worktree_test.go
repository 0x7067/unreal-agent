package dag

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	if _, err := runGit(ctx, dir, env, "init", "-b", "main"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, env, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, env, "commit", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWorktreeCapturesWIPAndAutoAppliesParallelBranches(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	// Add uncommitted WIP change to base.txt before DAG starts.
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("hello wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewWorktreeManager(repo, filepath.Join(t.TempDir(), "wt"))
	base, err := mgr.CaptureBase(ctx)
	if err != nil {
		t.Fatalf("CaptureBase: %v", err)
	}

	// Parallel branch A creates a.txt and sees WIP in base.txt.
	wtA, conflict, err := mgr.CreateWorktree(ctx, "dag-1", "a", base, nil)
	if err != nil || conflict {
		t.Fatalf("CreateWorktree a: err=%v conflict=%v", err, conflict)
	}
	gotBase, err := os.ReadFile(filepath.Join(wtA, "base.txt"))
	if err != nil || string(gotBase) != "hello wip\n" {
		t.Fatalf("worktree a did not see WIP snapshot: got %q, err=%v", string(gotBase), err)
	}
	if err := os.WriteFile(filepath.Join(wtA, "a.txt"), []byte("from a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shaA, statA, _, err := mgr.CommitWorktree(ctx, wtA, base, "node a")
	if err != nil || shaA == "" || !strings.Contains(statA, "a.txt") {
		t.Fatalf("CommitWorktree a: sha=%q stat=%q err=%v", shaA, statA, err)
	}

	// Parallel branch B creates b.txt.
	wtB, conflict, err := mgr.CreateWorktree(ctx, "dag-1", "b", base, nil)
	if err != nil || conflict {
		t.Fatalf("CreateWorktree b: err=%v conflict=%v", err, conflict)
	}
	if err := os.WriteFile(filepath.Join(wtB, "b.txt"), []byte("from b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shaB, _, _, err := mgr.CommitWorktree(ctx, wtB, base, "node b")
	if err != nil || shaB == "" {
		t.Fatalf("CommitWorktree b: sha=%q err=%v", shaB, err)
	}

	// AutoApply merges both disjoint terminal commits onto the main workspace.
	if err, cleanup := mgr.AutoApply(ctx, base, []string{shaA, shaB}); err != nil || cleanup != nil {
		t.Fatalf("AutoApply: %v (cleanup %v)", err, cleanup)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "a.txt")); err != nil || string(data) != "from a\n" {
		t.Fatalf("a.txt not applied: %q, %v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "b.txt")); err != nil || string(data) != "from b\n" {
		t.Fatalf("b.txt not applied: %q, %v", string(data), err)
	}
	// User's WIP in base.txt is still intact.
	if data, err := os.ReadFile(filepath.Join(repo, "base.txt")); err != nil || string(data) != "hello wip\n" {
		t.Fatalf("base.txt WIP lost: %q, %v", string(data), err)
	}

	if err := mgr.RemoveWorktree(ctx, wtA); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RemoveWorktree(ctx, wtB); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeAutoApplyDetectsConflictSafely(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewWorktreeManager(repo, filepath.Join(t.TempDir(), "wt"))
	base, err := mgr.CaptureBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wt, _, err := mgr.CreateWorktree(ctx, "dag-1", "a", base, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := mgr.RemoveWorktree(ctx, wt); err != nil {
			t.Error(err)
		}
	}()
	if err := os.WriteFile(filepath.Join(wt, "base.txt"), []byte("agent change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, _, _, err := mgr.CommitWorktree(ctx, wt, base, "agent change")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate user editing base.txt concurrently in main workspace.
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("user concurrent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err, cleanupErr := mgr.AutoApply(ctx, base, []string{sha})
	if cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	var conflictErr *ApplyConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected ApplyConflictError, got %v", err)
	}
	// Main workspace must not be clobbered.
	data, err := os.ReadFile(filepath.Join(repo, "base.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "user concurrent edit\n" {
		t.Fatalf("workspace was modified on conflict: %q", string(data))
	}
}

func TestCommitWorktreeReportsDiffFailure(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewWorktreeManager(repo, filepath.Join(t.TempDir(), "wt"))
	base, err := mgr.CaptureBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wt, _, err := mgr.CreateWorktree(ctx, "dag", "n", base, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mgr.RemoveWorktree(ctx, wt); err != nil {
			t.Error(err)
		}
	})
	if err := os.WriteFile(filepath.Join(wt, "n.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := mgr.CommitWorktree(ctx, wt, strings.Repeat("ab", 20), "change"); err == nil {
		t.Fatal("diff against an unknown base commit succeeded")
	}
}
