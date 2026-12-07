package dag

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ApplyConflictError is returned when auto-applying completed worktree commits
// cannot be applied cleanly onto the main workspace.
type ApplyConflictError struct {
	Commits []string
	Detail  string
}

func (e *ApplyConflictError) Error() string {
	return fmt.Sprintf("auto-apply conflict for commit(s) %s: %s", strings.Join(e.Commits, ", "), e.Detail)
}

// WorktreeManager handles ephemeral git worktrees for isolated DAG nodes and
// auto-applying clean results back to the main workspace. When the workspace is
// not a git repository, it degrades gracefully to a workspace-level mutex.
type WorktreeManager struct {
	workspace    string
	worktreeRoot string
	isGit        bool
	fallbackMu   sync.Mutex
}

func NewWorktreeManager(workspace, worktreeRoot string) *WorktreeManager {
	isGit := isGitRepository(workspace)
	return &WorktreeManager{
		workspace:    workspace,
		worktreeRoot: worktreeRoot,
		isGit:        isGit,
	}
}

func (m *WorktreeManager) IsGit() bool { return m.isGit }

func (m *WorktreeManager) LockFallback()   { m.fallbackMu.Lock() }
func (m *WorktreeManager) UnlockFallback() { m.fallbackMu.Unlock() }

func isGitRepository(dir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--is-inside-work-tree")
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// CaptureBase snapshots the current workspace state (HEAD plus any uncommitted
// tracked or untracked changes) into a commit SHA without modifying the user's
// real index, HEAD, or working tree. Returns "" when not in a git repo.
func (m *WorktreeManager) CaptureBase(ctx context.Context) (commit string, err error) {
	if !m.isGit {
		return "", nil
	}
	head, err := runGit(ctx, m.workspace, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve HEAD: %w", err)
	}
	head = strings.TrimSpace(head)

	status, err := runGit(ctx, m.workspace, nil, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("check git status: %w", err)
	}
	if strings.TrimSpace(status) == "" {
		return head, nil
	}

	// Build a temporary index so we snapshot WIP without touching .git/index.
	tmpIndexDir, err := os.MkdirTemp("", "unreal-dag-idx-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpIndexDir); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove temporary git index: %w", rmErr))
		}
	}()
	tmpIndex := filepath.Join(tmpIndexDir, "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)

	if _, err := runGit(ctx, m.workspace, env, "read-tree", head); err != nil {
		return "", fmt.Errorf("read-tree HEAD: %w", err)
	}
	if _, err := runGit(ctx, m.workspace, env, "add", "-A"); err != nil {
		return "", fmt.Errorf("stage WIP snapshot: %w", err)
	}
	tree, err := runGit(ctx, m.workspace, env, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write-tree WIP snapshot: %w", err)
	}
	commitEnv := append(env,
		"GIT_AUTHOR_NAME=unreal-agent-dag",
		"GIT_AUTHOR_EMAIL=dag@unreal-agent.local",
		"GIT_COMMITTER_NAME=unreal-agent-dag",
		"GIT_COMMITTER_EMAIL=dag@unreal-agent.local",
	)
	sha, err := runGit(ctx, m.workspace, commitEnv, "commit-tree", strings.TrimSpace(tree), "-p", head, "-m", "dag base WIP snapshot")
	if err != nil {
		return "", fmt.Errorf("commit-tree WIP snapshot: %w", err)
	}
	return strings.TrimSpace(sha), nil
}

// CreateWorktree creates an isolated detached worktree for a node.
// If multiple parentCommits are given (fan-in), it merges them on top of the
// first parent commit; if a merge conflict occurs, mergedConflict is true and
// conflict markers are left in the worktree for an agent node to resolve.
func (m *WorktreeManager) CreateWorktree(ctx context.Context, dagID, nodeID, baseCommit string, parentCommits []string) (wtPath string, mergedConflict bool, err error) {
	if !m.isGit {
		return m.workspace, false, nil
	}
	startCommit := baseCommit
	if len(parentCommits) > 0 {
		startCommit = parentCommits[0]
	}
	if startCommit == "" {
		return "", false, errors.New("missing base commit for worktree")
	}
	wtPath = filepath.Join(m.worktreeRoot, sanitizePathPart(dagID), sanitizePathPart(nodeID))
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
		return "", false, err
	}
	// A leftover worktree from an earlier attempt of this node must be gone
	// before git worktree add, or the new checkout is not the one we return.
	if err := m.RemoveWorktree(ctx, wtPath); err != nil {
		return "", false, fmt.Errorf("remove stale worktree: %w", err)
	}

	if _, err := runGit(ctx, m.workspace, nil, "worktree", "add", "--detach", wtPath, startCommit); err != nil {
		return "", false, fmt.Errorf("git worktree add: %w", err)
	}
	if len(parentCommits) > 1 {
		commitEnv := append(os.Environ(),
			"GIT_AUTHOR_NAME=unreal-agent-dag",
			"GIT_AUTHOR_EMAIL=dag@unreal-agent.local",
			"GIT_COMMITTER_NAME=unreal-agent-dag",
			"GIT_COMMITTER_EMAIL=dag@unreal-agent.local",
		)
		for _, other := range parentCommits[1:] {
			if _, mergeErr := runGit(ctx, wtPath, commitEnv, "merge", "--no-edit", other); mergeErr != nil {
				mergedConflict = true
				break
			}
		}
	}
	return wtPath, mergedConflict, nil
}

// CommitWorktree captures any changes made inside wtPath as a commit and
// returns its commit SHA, diff --stat, and bounded diff relative to baseCommit.
func (m *WorktreeManager) CommitWorktree(ctx context.Context, wtPath, baseCommit, message string) (commitSHA, diffStat, diff string, err error) {
	if !m.isGit || wtPath == "" || wtPath == m.workspace {
		return "", "", "", nil
	}
	status, err := runGit(ctx, wtPath, nil, "status", "--porcelain")
	if err != nil {
		return "", "", "", fmt.Errorf("worktree status: %w", err)
	}
	head, err := runGit(ctx, wtPath, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", "", "", fmt.Errorf("worktree HEAD: %w", err)
	}
	head = strings.TrimSpace(head)

	if strings.TrimSpace(status) != "" {
		commitEnv := append(os.Environ(),
			"GIT_AUTHOR_NAME=unreal-agent-dag",
			"GIT_AUTHOR_EMAIL=dag@unreal-agent.local",
			"GIT_COMMITTER_NAME=unreal-agent-dag",
			"GIT_COMMITTER_EMAIL=dag@unreal-agent.local",
		)
		if _, err := runGit(ctx, wtPath, nil, "add", "-A"); err != nil {
			return "", "", "", fmt.Errorf("worktree add: %w", err)
		}
		if _, err := runGit(ctx, wtPath, commitEnv, "commit", "--no-verify", "-m", message); err != nil {
			return "", "", "", fmt.Errorf("worktree commit: %w", err)
		}
		newHead, err := runGit(ctx, wtPath, nil, "rev-parse", "HEAD")
		if err != nil {
			return "", "", "", err
		}
		head = strings.TrimSpace(newHead)
	}

	if head == baseCommit {
		return "", "", "", nil
	}
	stat, err := runGit(ctx, wtPath, nil, "diff", "--stat", baseCommit+".."+head)
	if err != nil {
		return "", "", "", fmt.Errorf("worktree diff stat: %w", err)
	}
	rawDiff, err := runGit(ctx, wtPath, nil, "diff", baseCommit+".."+head)
	if err != nil {
		return "", "", "", fmt.Errorf("worktree diff: %w", err)
	}
	return head, strings.TrimSpace(stat), BoundText(rawDiff, MaxDiffBytes), nil
}

// AutoApply applies one or more terminal worktree commits back onto the main
// workspace relative to baseCommit. It verifies applicability before mutating
// the main workspace so a conflict never leaves partial edits behind.
// cleanupErr is set only when a temporary merge worktree could not be removed
// after the workspace change was already decided.
func (m *WorktreeManager) AutoApply(ctx context.Context, baseCommit string, terminalCommits []string) (applyErr, cleanupErr error) {
	if !m.isGit || baseCommit == "" || len(terminalCommits) == 0 {
		return nil, nil
	}
	targetCommit := terminalCommits[0]
	if len(terminalCommits) > 1 {
		// Merge multiple disjoint terminal commits in a temporary worktree first.
		mergeDir := filepath.Join(m.worktreeRoot, "auto-apply-merge")
		if err := m.RemoveWorktree(ctx, mergeDir); err != nil {
			return fmt.Errorf("remove stale merge worktree: %w", err), nil
		}
		if err := os.MkdirAll(filepath.Dir(mergeDir), 0o700); err != nil {
			return err, nil
		}
		if _, err := runGit(ctx, m.workspace, nil, "worktree", "add", "--detach", mergeDir, targetCommit); err != nil {
			return fmt.Errorf("create merge worktree: %w", err), nil
		}
		defer func() {
			if rmErr := m.RemoveWorktree(context.Background(), mergeDir); rmErr != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove merge worktree: %w", rmErr))
			}
		}()
		commitEnv := append(os.Environ(),
			"GIT_AUTHOR_NAME=unreal-agent-dag",
			"GIT_AUTHOR_EMAIL=dag@unreal-agent.local",
			"GIT_COMMITTER_NAME=unreal-agent-dag",
			"GIT_COMMITTER_EMAIL=dag@unreal-agent.local",
		)
		for _, other := range terminalCommits[1:] {
			if _, err := runGit(ctx, mergeDir, commitEnv, "merge", "--no-edit", other); err != nil {
				return &ApplyConflictError{Commits: terminalCommits, Detail: fmt.Sprintf("parallel branches conflict: %v", err)}, nil
			}
		}
		mergedHead, err := runGit(ctx, mergeDir, nil, "rev-parse", "HEAD")
		if err != nil {
			return err, nil
		}
		targetCommit = strings.TrimSpace(mergedHead)
	}

	patch, err := runGit(ctx, m.workspace, nil, "diff", "--binary", baseCommit+".."+targetCommit)
	if err != nil {
		return fmt.Errorf("generate apply patch: %w", err), nil
	}
	if strings.TrimSpace(patch) == "" {
		return nil, nil
	}
	if err := runGitStdin(ctx, m.workspace, patch, "apply", "--check"); err != nil {
		return &ApplyConflictError{Commits: terminalCommits, Detail: fmt.Sprintf("patch does not apply cleanly to workspace: %v", err)}, nil
	}
	if err := runGitStdin(ctx, m.workspace, patch, "apply"); err != nil {
		return &ApplyConflictError{Commits: terminalCommits, Detail: fmt.Sprintf("git apply failed: %v", err)}, nil
	}
	return nil, nil
}

func (m *WorktreeManager) RemoveWorktree(ctx context.Context, wtPath string) error {
	if !m.isGit || wtPath == "" || wtPath == m.workspace {
		return nil
	}
	_, gitErr := runGit(ctx, m.workspace, nil, "worktree", "remove", "--force", wtPath)
	rmErr := os.RemoveAll(wtPath)
	if _, statErr := os.Stat(wtPath); statErr == nil {
		return errors.Join(fmt.Errorf("worktree %s still exists", wtPath), gitErr, rmErr)
	}
	if _, pruneErr := runGit(ctx, m.workspace, nil, "worktree", "prune"); pruneErr != nil {
		return fmt.Errorf("prune worktrees: %w", pruneErr)
	}
	return nil
}

func sanitizePathPart(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "node"
	}
	return b.String()
}

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

func runGitStdin(ctx context.Context, dir, stdin string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return nil
}
