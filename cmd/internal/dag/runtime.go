package dag

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

type RuntimeConfig struct {
	Workspace string
	StateDir  string
	Shell     string
	Inbox     inbox.Writer
	Executor  NodeExecutor
}

type StartRequest struct {
	Name        string     `json:"name"`
	Nodes       []NodeSpec `json:"nodes"`
	Concurrency int        `json:"concurrency,omitempty"`
	AutoApply   *bool      `json:"auto_apply,omitempty"`
}

type runningNode struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type waiter struct {
	dagID  string
	after  uint64
	notify chan Snapshot
}

type Runtime struct {
	ctx       context.Context
	cancel    context.CancelFunc
	workspace string
	stateDir  string
	inbox     inbox.Writer
	executor  NodeExecutor
	worktrees *WorktreeManager

	mu          sync.Mutex
	graphs      map[string]*Graph
	order       []string
	running     map[string]map[string]*runningNode // dagID -> nodeID -> handle
	subscribers map[uint64]chan Snapshot
	nextSubID   uint64
	waiters     []*waiter
	wg          sync.WaitGroup
}

func NewRuntime(parentCtx context.Context, cfg RuntimeConfig) *Runtime {
	ctx, cancel := context.WithCancel(parentCtx)
	stateDir := cfg.StateDir
	if stateDir == "" {
		stateDir = filepath.Join(os.TempDir(), "unreal-agent-dag")
	}
	executor := cfg.Executor
	if executor == nil {
		executor = MultiExecutor{Shell: ShellExecutor{Shell: cfg.Shell}}
	}
	return &Runtime{
		ctx:         ctx,
		cancel:      cancel,
		workspace:   cfg.Workspace,
		stateDir:    stateDir,
		inbox:       cfg.Inbox,
		executor:    executor,
		worktrees:   NewWorktreeManager(cfg.Workspace, filepath.Join(stateDir, "worktrees")),
		graphs:      make(map[string]*Graph),
		running:     make(map[string]map[string]*runningNode),
		subscribers: make(map[uint64]chan Snapshot),
	}
}

func (r *Runtime) Close() {
	r.cancel()
	r.wg.Wait()
}

func (r *Runtime) Subscribe() (<-chan Snapshot, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextSubID++
	id := r.nextSubID
	ch := make(chan Snapshot, 32)
	r.subscribers[id] = ch
	return ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if sub, ok := r.subscribers[id]; ok {
			delete(r.subscribers, id)
			close(sub)
		}
	}
}

func (r *Runtime) Start(ctx context.Context, req StartRequest) (Snapshot, error) {
	autoApply := true
	if req.AutoApply != nil {
		autoApply = *req.AutoApply
	}
	dagID := "dag-" + uuid.New().String()[:8]
	now := time.Now()
	g, err := NewGraph(dagID, req.Name, req.Nodes, req.Concurrency, autoApply, now)
	if err != nil {
		return Snapshot{}, err
	}

	// Capture base git state (including uncommitted WIP) if any node uses worktree isolation.
	needsWorktree := false
	for _, spec := range req.Nodes {
		if spec.Isolation == IsolationWorktree {
			needsWorktree = true
			break
		}
	}
	if needsWorktree && r.worktrees.IsGit() {
		base, err := r.worktrees.CaptureBase(ctx)
		if err != nil {
			return Snapshot{}, fmt.Errorf("capture workspace base commit: %w", err)
		}
		g.BaseCommit = base
	}

	r.mu.Lock()
	r.graphs[dagID] = g
	r.order = append(r.order, dagID)
	r.running[dagID] = make(map[string]*runningNode)
	r.scheduleLocked(g)
	snap := g.Snapshot()
	r.broadcastLocked(snap, false)
	r.mu.Unlock()

	return snap, nil
}

func (r *Runtime) Status(dagID string) (Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, err := r.resolveGraphLocked(dagID)
	if err != nil {
		return Snapshot{}, err
	}
	return g.Snapshot(), nil
}

func (r *Runtime) List() []Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Snapshot, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.graphs[id].Snapshot())
	}
	return out
}

func (r *Runtime) Amend(dagID string, nodes []NodeSpec) (Snapshot, error) {
	r.mu.Lock()
	g, err := r.resolveGraphLocked(dagID)
	if err != nil {
		r.mu.Unlock()
		return Snapshot{}, err
	}
	if err := g.Amend(nodes, time.Now()); err != nil {
		r.mu.Unlock()
		return Snapshot{}, err
	}
	if g.BaseCommit == "" && r.worktrees.IsGit() {
		for _, spec := range nodes {
			if spec.Isolation == IsolationWorktree {
				r.mu.Unlock()
				base, capErr := r.worktrees.CaptureBase(r.ctx)
				r.mu.Lock()
				if capErr == nil && g.BaseCommit == "" {
					g.BaseCommit = base
				}
				break
			}
		}
	}
	r.scheduleLocked(g)
	snap := g.Snapshot()
	r.broadcastLocked(snap, false)
	r.mu.Unlock()
	return snap, nil
}

func (r *Runtime) Retry(dagID, nodeID, prompt, command string) (Snapshot, error) {
	r.mu.Lock()
	g, err := r.resolveGraphLocked(dagID)
	if err != nil {
		r.mu.Unlock()
		return Snapshot{}, err
	}
	if err := g.Retry(nodeID, prompt, command, time.Now()); err != nil {
		r.mu.Unlock()
		return Snapshot{}, err
	}
	r.scheduleLocked(g)
	snap := g.Snapshot()
	r.broadcastLocked(snap, false)
	r.mu.Unlock()
	return snap, nil
}

func (r *Runtime) Cancel(dagID, nodeID, reason string) (Snapshot, error) {
	r.mu.Lock()
	g, err := r.resolveGraphLocked(dagID)
	if err != nil {
		r.mu.Unlock()
		return Snapshot{}, err
	}
	var toStop []string
	if strings.TrimSpace(nodeID) == "" {
		toStop = g.CancelAll(reason, time.Now())
	} else {
		toStop, err = g.CancelNode(nodeID, reason, time.Now())
		if err != nil {
			r.mu.Unlock()
			return Snapshot{}, err
		}
	}
	for _, nid := range toStop {
		if handle := r.running[g.ID][nid]; handle != nil {
			handle.cancel()
		}
	}
	r.scheduleLocked(g)
	snap := g.Snapshot()
	r.broadcastLocked(snap, snap.Status.Terminal())
	r.mu.Unlock()
	return snap, nil
}

func (r *Runtime) SetPaused(dagID string, paused bool) (Snapshot, error) {
	r.mu.Lock()
	g, err := r.resolveGraphLocked(dagID)
	if err != nil {
		r.mu.Unlock()
		return Snapshot{}, err
	}
	g.SetPaused(paused, time.Now())
	if !paused {
		r.scheduleLocked(g)
	}
	snap := g.Snapshot()
	r.broadcastLocked(snap, false)
	r.mu.Unlock()
	return snap, nil
}

// Wait blocks until the DAG hits its next milestone (terminal state, node
// failure, or notify-enabled node completion) or until ctx/timeout expires.
func (r *Runtime) Wait(ctx context.Context, dagID string, timeout time.Duration) (Snapshot, error) {
	r.mu.Lock()
	g, err := r.resolveGraphLocked(dagID)
	if err != nil {
		r.mu.Unlock()
		return Snapshot{}, err
	}
	snap := g.Snapshot()
	if snap.Status.Terminal() {
		r.mu.Unlock()
		return snap, nil
	}
	w := &waiter{
		dagID:  g.ID,
		after:  snap.Generation,
		notify: make(chan Snapshot, 1),
	}
	r.waiters = append(r.waiters, w)
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		r.waiters = slices.DeleteFunc(r.waiters, func(x *waiter) bool { return x == w })
		r.mu.Unlock()
	}()

	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	select {
	case updated := <-w.notify:
		return updated, nil
	case <-timer:
		return r.Status(g.ID)
	case <-ctx.Done():
		return Snapshot{}, ctx.Err()
	}
}

func (r *Runtime) resolveGraphLocked(dagID string) (*Graph, error) {
	dagID = strings.TrimSpace(dagID)
	if dagID == "" {
		if len(r.order) == 0 {
			return nil, errors.New("no DAG has been started")
		}
		dagID = r.order[len(r.order)-1]
	}
	g, ok := r.graphs[dagID]
	if !ok {
		return nil, fmt.Errorf("unknown dag_id %q", dagID)
	}
	return g, nil
}

func (r *Runtime) scheduleLocked(g *Graph) {
	ready := g.ReadyNodes()
	for _, nodeID := range ready {
		nodeState, ok := g.Node(nodeID)
		if !ok {
			continue
		}
		if err := g.StartNode(nodeID, "", time.Now()); err != nil {
			continue
		}
		parentCommits := g.ParentCommits(nodeID)
		upstreamCtx := g.FormatUpstreamContext(nodeID)
		upstreamEnv := buildUpstreamEnv(g, nodeState.Spec.DependsOn)
		baseCommit := g.BaseCommit

		nodeCtx, nodeCancel := context.WithCancel(r.ctx)
		handle := &runningNode{cancel: nodeCancel, done: make(chan struct{})}
		r.running[g.ID][nodeID] = handle

		r.wg.Go(func() {
			defer close(handle.done)
			defer nodeCancel()
			r.executeNode(nodeCtx, g.ID, nodeState.Spec, baseCommit, parentCommits, upstreamCtx, upstreamEnv)
		})
	}
}

func (r *Runtime) executeNode(
	ctx context.Context,
	dagID string,
	spec NodeSpec,
	baseCommit string,
	parentCommits []string,
	upstreamCtx string,
	upstreamEnv []string,
) {
	workDir := r.workspace
	wtPath := ""
	mergedConflict := false
	lockedFallback := false

	if spec.Isolation == IsolationWorktree {
		if r.worktrees.IsGit() {
			var err error
			wtPath, mergedConflict, err = r.worktrees.CreateWorktree(ctx, dagID, spec.ID, baseCommit, parentCommits)
			if err != nil {
				r.finishNode(dagID, spec.ID, wtPath, NodeOutput{Error: err.Error()}, err)
				return
			}
			workDir = wtPath
			r.mu.Lock()
			if g, ok := r.graphs[dagID]; ok {
				if n, exists := g.nodes[spec.ID]; exists {
					n.WorktreePath = wtPath
				}
			}
			r.mu.Unlock()
		} else {
			r.worktrees.LockFallback()
			lockedFallback = true
		}
	}
	if lockedFallback {
		defer r.worktrees.UnlockFallback()
	}

	outputDir := filepath.Join(r.stateDir, "runs", sanitizePathPart(dagID))
	out, execErr := r.executor.Execute(ctx, NodeExecRequest{
		DAGID:           dagID,
		Node:            spec,
		WorkDir:         workDir,
		BaseCommit:      baseCommit,
		UpstreamContext: upstreamCtx,
		UpstreamEnv:     upstreamEnv,
		MergedConflict:  mergedConflict,
		OutputDir:       outputDir,
		OnActivity: func(activity string) {
			r.mu.Lock()
			if g, ok := r.graphs[dagID]; ok {
				g.UpdateActivity(spec.ID, activity, time.Now())
				r.broadcastLocked(g.Snapshot(), false)
			}
			r.mu.Unlock()
		},
	})

	if execErr == nil && spec.Isolation == IsolationWorktree && wtPath != "" {
		commitBase := baseCommit
		if len(parentCommits) == 1 {
			commitBase = parentCommits[0]
		}
		sha, stat, diff, commitErr := r.worktrees.CommitWorktree(ctx, wtPath, commitBase, fmt.Sprintf("dag %s node %s", dagID, spec.ID))
		if commitErr != nil {
			out.Error = commitErr.Error()
			execErr = commitErr
		} else {
			out.Commit = sha
			out.DiffStat = stat
			out.Diff = diff
		}
	}

	r.finishNode(dagID, spec.ID, wtPath, out, execErr)
}

func (r *Runtime) finishNode(dagID, nodeID, wtPath string, out NodeOutput, execErr error) {
	r.mu.Lock()
	g, ok := r.graphs[dagID]
	if !ok {
		r.mu.Unlock()
		return
	}
	delete(r.running[dagID], nodeID)

	nodeState, exists := g.Node(nodeID)
	if !exists || nodeState.Status != StatusRunning {
		r.mu.Unlock()
		if wtPath != "" {
			r.noteCleanup(dagID, r.worktrees.RemoveWorktree(context.Background(), wtPath))
		}
		return
	}

	now := time.Now()
	milestone := false
	var eventNote string
	if execErr != nil {
		if err := g.FailNode(nodeID, out, now); err != nil {
			eventNote = err.Error()
		} else {
			eventNote = fmt.Sprintf("DAG %q (%s): node %q failed: %s", g.Name, g.ID, nodeID, firstLine(out.Error))
		}
		milestone = true
		if wtPath != "" {
			path := wtPath
			go func() {
				r.noteCleanup(dagID, r.worktrees.RemoveWorktree(context.Background(), path))
			}()
		}
	} else if err := g.CompleteNode(nodeID, out, now); err != nil {
		milestone = true
		eventNote = err.Error()
	} else if nodeState.Spec.Notify {
		milestone = true
		eventNote = fmt.Sprintf("DAG %q (%s): node %q completed.", g.Name, g.ID, nodeID)
	}

	r.scheduleLocked(g)

	// Auto-apply if the DAG just finished cleanly.
	shouldAutoApply := g.Status == DAGCompleted && g.AutoApply && !g.Applied
	var applyBase string
	var applyCommits []string
	var cleanupPaths []string
	if shouldAutoApply {
		applyBase = g.BaseCommit
		applyCommits = g.TerminalWorktreeCommits()
		for _, n := range g.nodes {
			if n.WorktreePath != "" {
				cleanupPaths = append(cleanupPaths, n.WorktreePath)
			}
		}
	}
	r.mu.Unlock()

	if shouldAutoApply {
		applyErr, cleanupErr := r.worktrees.AutoApply(r.ctx, applyBase, applyCommits)
		r.mu.Lock()
		if cleanupErr != nil {
			g.recordCleanup(cleanupErr)
		}
		if applyErr != nil {
			g.ApplyError = applyErr.Error()
			eventNote = fmt.Sprintf("DAG %q (%s) completed, but auto-apply hit a conflict: %s", g.Name, g.ID, applyErr.Error())
		} else {
			g.Applied = true
			eventNote = fmt.Sprintf("DAG %q (%s) completed cleanly and auto-applied changes.", g.Name, g.ID)
			for _, p := range cleanupPaths {
				if err := r.worktrees.RemoveWorktree(context.Background(), p); err != nil {
					g.recordCleanup(err)
				}
			}
		}
		if g.CleanupError != "" {
			eventNote += " Worktree cleanup failed: " + g.CleanupError
		}
		g.touch(time.Now())
		snap := g.Snapshot()
		r.broadcastLocked(snap, true)
		r.mu.Unlock()
		if err := r.notifySupervisor(snap, eventNote); err != nil {
			r.noteCleanup(snap.ID, fmt.Errorf("notify supervisor: %w", err))
		}
		return
	}

	r.mu.Lock()
	if g.Status.Terminal() {
		milestone = true
		if eventNote == "" {
			eventNote = fmt.Sprintf("DAG %q (%s) finished with status %s.", g.Name, g.ID, g.Status)
		}
	}
	snap := g.Snapshot()
	r.broadcastLocked(snap, milestone)
	r.mu.Unlock()

	if milestone && eventNote != "" {
		if err := r.notifySupervisor(snap, eventNote); err != nil {
			r.noteCleanup(snap.ID, fmt.Errorf("notify supervisor: %w", err))
		}
	}
}

func (r *Runtime) broadcastLocked(snap Snapshot, milestone bool) {
	for _, ch := range r.subscribers {
		select {
		case ch <- snap:
		default:
			// Drop stale frame if subscriber is slow; next update carries full state.
		}
	}
	if milestone {
		for _, w := range r.waiters {
			if w.dagID == snap.ID && snap.Generation > w.after {
				select {
				case w.notify <- snap:
				default:
				}
			}
		}
	}
}

func (r *Runtime) noteCleanup(dagID string, err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.graphs[dagID]
	if !ok {
		return
	}
	g.recordCleanup(err)
	g.touch(time.Now())
}

func (r *Runtime) notifySupervisor(snap Snapshot, summary string) error {
	if r.inbox == nil {
		return nil
	}
	msg := fmt.Sprintf("[DAG event] %s\nUse `DAG` with action=\"status\" and dag_id=%q for details.", summary, snap.ID)
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	eventID := inbox.ID("dag:" + snap.ID + ":gen:" + strconv.FormatUint(snap.Generation, 10))
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
	defer cancel()
	return r.inbox.Submit(ctx, inbox.Input{
		ID:      eventID,
		Kind:    inbox.InputExternal,
		Payload: payload,
	})
}

func buildUpstreamEnv(g *Graph, deps []string) []string {
	var env []string
	for _, depID := range deps {
		n, ok := g.nodes[depID]
		if !ok {
			continue
		}
		prefix := "DAG_DEP_" + strings.ToUpper(sanitizePathPart(depID)) + "_"
		env = append(env, prefix+"STATUS="+string(n.Status))
		if n.Output.Commit != "" {
			env = append(env, prefix+"COMMIT="+n.Output.Commit)
		}
		if n.Output.OutputPath != "" {
			env = append(env, prefix+"OUTPUT_FILE="+n.Output.OutputPath)
		}
	}
	return env
}
