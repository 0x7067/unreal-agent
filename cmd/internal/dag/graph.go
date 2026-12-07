// Package dag implements an async-first directed acyclic graph (DAG) task
// decomposition engine with git worktree isolation and supervisor controls.
package dag

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type NodeKind string

const (
	KindAgent NodeKind = "agent"
	KindShell NodeKind = "shell"
)

type Isolation string

const (
	IsolationReadOnly Isolation = "read_only"
	IsolationWorktree Isolation = "worktree"
)

type NodeStatus string

const (
	StatusPending   NodeStatus = "pending"
	StatusRunning   NodeStatus = "running"
	StatusCompleted NodeStatus = "completed"
	StatusFailed    NodeStatus = "failed"
	StatusCanceled  NodeStatus = "canceled"
	StatusSkipped   NodeStatus = "skipped"
)

func (s NodeStatus) Terminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusCanceled, StatusSkipped:
		return true
	default:
		return false
	}
}

type DAGStatus string

const (
	DAGRunning   DAGStatus = "running"
	DAGCompleted DAGStatus = "completed"
	DAGFailed    DAGStatus = "failed"
	DAGCanceled  DAGStatus = "canceled"
)

func (s DAGStatus) Terminal() bool {
	switch s {
	case DAGCompleted, DAGFailed, DAGCanceled:
		return true
	default:
		return false
	}
}

const (
	DefaultConcurrency    = 4
	MaxConcurrency        = 16
	MaxSummaryBytes       = 12 * 1024
	MaxDiffBytes          = 32 * 1024
	MaxUpstreamPromptSize = 32 * 1024
)

type NodeSpec struct {
	ID        string    `json:"id"`
	Title     string    `json:"title,omitempty"`
	Kind      NodeKind  `json:"kind"`
	Isolation Isolation `json:"isolation,omitempty"`
	DependsOn []string  `json:"depends_on,omitempty"`
	Prompt    string    `json:"prompt,omitempty"`
	Command   string    `json:"command,omitempty"`
	Tools     []string  `json:"tools,omitempty"`
	Notify    bool      `json:"notify,omitempty"`
}

type NodeOutput struct {
	Summary    string `json:"summary,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Commit     string `json:"commit,omitempty"`
	DiffStat   string `json:"diff_stat,omitempty"`
	Diff       string `json:"diff,omitempty"`
	OutputPath string `json:"output_path,omitempty"`
	Error      string `json:"error,omitempty"`
}

type NodeState struct {
	Spec         NodeSpec   `json:"spec"`
	Status       NodeStatus `json:"status"`
	Attempt      int        `json:"attempt"`
	StartedAt    time.Time  `json:"started_at,omitempty"`
	FinishedAt   time.Time  `json:"finished_at,omitempty"`
	Activity     string     `json:"activity,omitempty"`
	Output       NodeOutput `json:"output,omitempty"`
	WorktreePath string     `json:"worktree_path,omitempty"`
}

type Snapshot struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Status       DAGStatus   `json:"status"`
	Concurrency  int         `json:"concurrency"`
	AutoApply    bool        `json:"auto_apply"`
	Paused       bool        `json:"paused"`
	Applied      bool        `json:"applied,omitempty"`
	ApplyError   string      `json:"apply_error,omitempty"`
	CleanupError string      `json:"cleanup_error,omitempty"`
	BaseCommit   string      `json:"base_commit,omitempty"`
	Generation   uint64      `json:"generation"`
	CreatedAt    time.Time   `json:"created_at"`
	UpdatedAt    time.Time   `json:"updated_at"`
	Nodes        []NodeState `json:"nodes"`
	Layers       [][]string  `json:"layers"`
}

type Graph struct {
	ID           string
	Name         string
	Status       DAGStatus
	Concurrency  int
	AutoApply    bool
	Paused       bool
	Applied      bool
	ApplyError   string
	CleanupError string
	BaseCommit   string
	Generation   uint64
	CreatedAt    time.Time
	UpdatedAt    time.Time

	nodes map[string]*NodeState
	order []string
}

func normalizeSpec(spec NodeSpec) (NodeSpec, error) {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Title = strings.TrimSpace(spec.Title)
	spec.Prompt = strings.TrimSpace(spec.Prompt)
	spec.Command = strings.TrimSpace(spec.Command)
	if spec.ID == "" {
		return NodeSpec{}, errors.New("node id must not be empty")
	}
	if strings.ContainsAny(spec.ID, " \t\r\n/\\:") {
		return NodeSpec{}, fmt.Errorf("node id %q contains invalid characters", spec.ID)
	}
	if spec.Title == "" {
		spec.Title = spec.ID
	}
	switch spec.Kind {
	case KindAgent:
		if spec.Prompt == "" {
			return NodeSpec{}, fmt.Errorf("agent node %q requires prompt", spec.ID)
		}
		if spec.Command != "" {
			return NodeSpec{}, fmt.Errorf("agent node %q must not set command", spec.ID)
		}
	case KindShell:
		if spec.Command == "" {
			return NodeSpec{}, fmt.Errorf("shell node %q requires command", spec.ID)
		}
		if spec.Prompt != "" {
			return NodeSpec{}, fmt.Errorf("shell node %q must not set prompt", spec.ID)
		}
	default:
		return NodeSpec{}, fmt.Errorf("node %q has unsupported kind %q (want %q or %q)", spec.ID, spec.Kind, KindAgent, KindShell)
	}
	if spec.Isolation == "" {
		spec.Isolation = IsolationReadOnly
	}
	switch spec.Isolation {
	case IsolationReadOnly, IsolationWorktree:
	default:
		return NodeSpec{}, fmt.Errorf("node %q has unsupported isolation %q (want %q or %q)", spec.ID, spec.Isolation, IsolationReadOnly, IsolationWorktree)
	}
	seenDep := make(map[string]struct{}, len(spec.DependsOn))
	deps := make([]string, 0, len(spec.DependsOn))
	for _, dep := range spec.DependsOn {
		dep = strings.TrimSpace(dep)
		if dep == "" {
			return NodeSpec{}, fmt.Errorf("node %q has empty dependency", spec.ID)
		}
		if dep == spec.ID {
			return NodeSpec{}, fmt.Errorf("node %q cannot depend on itself", spec.ID)
		}
		if _, dup := seenDep[dep]; dup {
			return NodeSpec{}, fmt.Errorf("node %q has duplicate dependency %q", spec.ID, dep)
		}
		seenDep[dep] = struct{}{}
		deps = append(deps, dep)
	}
	spec.DependsOn = deps
	spec.Tools = slices.Clone(spec.Tools)
	return spec, nil
}

func NewGraph(id, name string, specs []NodeSpec, concurrency int, autoApply bool, now time.Time) (*Graph, error) {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" {
		return nil, errors.New("dag id must not be empty")
	}
	if name == "" {
		name = id
	}
	if len(specs) == 0 {
		return nil, errors.New("dag requires at least one node")
	}
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	if concurrency > MaxConcurrency {
		concurrency = MaxConcurrency
	}
	g := &Graph{
		ID:          id,
		Name:        name,
		Status:      DAGRunning,
		Concurrency: concurrency,
		AutoApply:   autoApply,
		Generation:  1,
		CreatedAt:   now,
		UpdatedAt:   now,
		nodes:       make(map[string]*NodeState, len(specs)),
		order:       make([]string, 0, len(specs)),
	}
	for _, raw := range specs {
		spec, err := normalizeSpec(raw)
		if err != nil {
			return nil, err
		}
		if _, exists := g.nodes[spec.ID]; exists {
			return nil, fmt.Errorf("duplicate node id %q", spec.ID)
		}
		g.nodes[spec.ID] = &NodeState{Spec: spec, Status: StatusPending}
		g.order = append(g.order, spec.ID)
	}
	if err := validateDAG(g.nodes, g.order); err != nil {
		return nil, err
	}
	return g, nil
}

func validateDAG(nodes map[string]*NodeState, order []string) error {
	inDegree := make(map[string]int, len(nodes))
	dependents := make(map[string][]string, len(nodes))
	for _, id := range order {
		n := nodes[id]
		inDegree[id] = len(n.Spec.DependsOn)
		for _, dep := range n.Spec.DependsOn {
			if _, ok := nodes[dep]; !ok {
				return fmt.Errorf("node %q depends on unknown node %q", id, dep)
			}
			dependents[dep] = append(dependents[dep], id)
		}
	}
	queue := make([]string, 0, len(order))
	for _, id := range order {
		if inDegree[id] == 0 {
			queue = append(queue, id)
		}
	}
	visited := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range dependents[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(order) {
		return errors.New("dag contains a dependency cycle")
	}
	return nil
}

func (g *Graph) Node(id string) (NodeState, bool) {
	n, ok := g.nodes[id]
	if !ok {
		return NodeState{}, false
	}
	return cloneNodeState(*n), true
}

func (g *Graph) TopologicalLayers() [][]string {
	depth := make(map[string]int, len(g.nodes))
	var compute func(string) int
	compute = func(id string) int {
		if d, ok := depth[id]; ok {
			return d
		}
		maxDep := -1
		for _, dep := range g.nodes[id].Spec.DependsOn {
			if d := compute(dep); d > maxDep {
				maxDep = d
			}
		}
		depth[id] = maxDep + 1
		return depth[id]
	}
	maxLayer := 0
	for _, id := range g.order {
		if d := compute(id); d > maxLayer {
			maxLayer = d
		}
	}
	layers := make([][]string, maxLayer+1)
	for _, id := range g.order {
		d := depth[id]
		layers[d] = append(layers[d], id)
	}
	return layers
}

func (g *Graph) RunningCount() int {
	count := 0
	for _, id := range g.order {
		if g.nodes[id].Status == StatusRunning {
			count++
		}
	}
	return count
}

// ReadyNodes returns pending node IDs whose dependencies are all completed,
// capped by available concurrency slots. Returns nil if paused or terminal.
func (g *Graph) ReadyNodes() []string {
	if g.Paused || g.Status.Terminal() {
		return nil
	}
	slots := g.Concurrency - g.RunningCount()
	if slots <= 0 {
		return nil
	}
	var ready []string
	for _, id := range g.order {
		if len(ready) >= slots {
			break
		}
		n := g.nodes[id]
		if n.Status != StatusPending {
			continue
		}
		allDone := true
		for _, dep := range n.Spec.DependsOn {
			if g.nodes[dep].Status != StatusCompleted {
				allDone = false
				break
			}
		}
		if allDone {
			ready = append(ready, id)
		}
	}
	return ready
}

func (g *Graph) StartNode(id string, worktreePath string, now time.Time) error {
	n, ok := g.nodes[id]
	if !ok {
		return fmt.Errorf("unknown node %q", id)
	}
	if n.Status != StatusPending {
		return fmt.Errorf("node %q is %s, cannot start", id, n.Status)
	}
	n.Status = StatusRunning
	n.Attempt++
	n.StartedAt = now
	n.FinishedAt = time.Time{}
	n.Activity = "starting"
	n.Output = NodeOutput{}
	n.WorktreePath = worktreePath
	g.touch(now)
	return nil
}

func (g *Graph) UpdateActivity(id, activity string, now time.Time) {
	if n, ok := g.nodes[id]; ok && n.Status == StatusRunning {
		n.Activity = activity
		g.UpdatedAt = now
	}
}

func (g *Graph) CompleteNode(id string, out NodeOutput, now time.Time) error {
	n, ok := g.nodes[id]
	if !ok {
		return fmt.Errorf("unknown node %q", id)
	}
	if n.Status != StatusRunning {
		return fmt.Errorf("node %q is %s, cannot complete", id, n.Status)
	}
	n.Status = StatusCompleted
	n.FinishedAt = now
	n.Activity = ""
	n.Output = out
	g.recomputeStatus()
	g.touch(now)
	return nil
}

func (g *Graph) FailNode(id string, out NodeOutput, now time.Time) error {
	n, ok := g.nodes[id]
	if !ok {
		return fmt.Errorf("unknown node %q", id)
	}
	if n.Status != StatusRunning && n.Status != StatusPending {
		return fmt.Errorf("node %q is %s, cannot fail", id, n.Status)
	}
	n.Status = StatusFailed
	n.FinishedAt = now
	n.Activity = ""
	n.Output = out
	for _, desc := range g.descendants(id) {
		dn := g.nodes[desc]
		if dn.Status == StatusPending {
			dn.Status = StatusSkipped
			dn.FinishedAt = now
			dn.Output = NodeOutput{Error: fmt.Sprintf("skipped because upstream node %q failed", id)}
		}
	}
	g.recomputeStatus()
	g.touch(now)
	return nil
}

// CancelNode marks id and its non-terminal descendants canceled, returning any
// node IDs that were actively running and must be stopped by the runtime.
func (g *Graph) CancelNode(id, reason string, now time.Time) ([]string, error) {
	if _, ok := g.nodes[id]; !ok {
		return nil, fmt.Errorf("unknown node %q", id)
	}
	if reason == "" {
		reason = "canceled"
	}
	targets := append([]string{id}, g.descendants(id)...)
	var stopRunning []string
	for _, tid := range targets {
		tn := g.nodes[tid]
		if tn.Status == StatusCompleted || tn.Status == StatusFailed || tn.Status == StatusCanceled {
			continue
		}
		if tn.Status == StatusRunning {
			stopRunning = append(stopRunning, tid)
		}
		tn.Status = StatusCanceled
		tn.FinishedAt = now
		tn.Activity = ""
		if tid == id {
			tn.Output = NodeOutput{Error: reason}
		} else {
			tn.Output = NodeOutput{Error: fmt.Sprintf("canceled because upstream node %q was canceled", id)}
		}
	}
	g.recomputeStatus()
	g.touch(now)
	return stopRunning, nil
}

func (g *Graph) CancelAll(reason string, now time.Time) []string {
	if reason == "" {
		reason = "dag canceled"
	}
	var stopRunning []string
	for _, id := range g.order {
		n := g.nodes[id]
		if n.Status.Terminal() {
			continue
		}
		if n.Status == StatusRunning {
			stopRunning = append(stopRunning, id)
		}
		n.Status = StatusCanceled
		n.FinishedAt = now
		n.Activity = ""
		n.Output = NodeOutput{Error: reason}
	}
	g.Status = DAGCanceled
	g.touch(now)
	return stopRunning
}

// Amend atomically adds new nodes or updates pending/failed nodes.
// Running or completed nodes cannot be modified.
func (g *Graph) Amend(specs []NodeSpec, now time.Time) error {
	if len(specs) == 0 {
		return errors.New("amend requires at least one node")
	}
	candidate := make(map[string]*NodeState, len(g.nodes)+len(specs))
	for id, n := range g.nodes {
		cp := cloneNodeState(*n)
		candidate[id] = &cp
	}
	candidateOrder := slices.Clone(g.order)

	seenInBatch := make(map[string]struct{}, len(specs))
	for _, raw := range specs {
		spec, err := normalizeSpec(raw)
		if err != nil {
			return err
		}
		if _, dup := seenInBatch[spec.ID]; dup {
			return fmt.Errorf("duplicate node id %q in amend", spec.ID)
		}
		seenInBatch[spec.ID] = struct{}{}
		if existing, exists := candidate[spec.ID]; exists {
			if existing.Status == StatusRunning || existing.Status == StatusCompleted {
				return fmt.Errorf("cannot amend %s node %q", existing.Status, spec.ID)
			}
			existing.Spec = spec
			existing.Status = StatusPending
			existing.Output = NodeOutput{}
			existing.FinishedAt = time.Time{}
		} else {
			candidate[spec.ID] = &NodeState{Spec: spec, Status: StatusPending}
			candidateOrder = append(candidateOrder, spec.ID)
		}
	}
	if err := validateDAG(candidate, candidateOrder); err != nil {
		return err
	}
	g.nodes = candidate
	g.order = candidateOrder
	g.Applied = false
	g.ApplyError = ""
	g.recomputeStatus()
	g.touch(now)
	return nil
}

// Retry resets a failed or canceled node (and its skipped/canceled descendants
// that have no other failed/canceled dependencies) back to pending.
func (g *Graph) Retry(id, prompt, command string, now time.Time) error {
	n, ok := g.nodes[id]
	if !ok {
		return fmt.Errorf("unknown node %q", id)
	}
	if n.Status != StatusFailed && n.Status != StatusCanceled {
		return fmt.Errorf("node %q is %s; only failed or canceled nodes can be retried", id, n.Status)
	}
	spec := n.Spec
	if strings.TrimSpace(prompt) != "" {
		if spec.Kind != KindAgent {
			return fmt.Errorf("cannot set prompt on %s node %q", spec.Kind, id)
		}
		spec.Prompt = strings.TrimSpace(prompt)
	}
	if strings.TrimSpace(command) != "" {
		if spec.Kind != KindShell {
			return fmt.Errorf("cannot set command on %s node %q", spec.Kind, id)
		}
		spec.Command = strings.TrimSpace(command)
	}
	n.Spec = spec
	n.Status = StatusPending
	n.Output = NodeOutput{}
	n.FinishedAt = time.Time{}
	n.Activity = ""

	for _, desc := range g.descendants(id) {
		dn := g.nodes[desc]
		if dn.Status != StatusSkipped && dn.Status != StatusCanceled {
			continue
		}
		blocked := false
		for _, dep := range dn.Spec.DependsOn {
			ds := g.nodes[dep].Status
			if ds == StatusFailed || ds == StatusCanceled || ds == StatusSkipped {
				blocked = true
				break
			}
		}
		if !blocked {
			dn.Status = StatusPending
			dn.Output = NodeOutput{}
			dn.FinishedAt = time.Time{}
			dn.Activity = ""
		}
	}
	g.Applied = false
	g.ApplyError = ""
	g.recomputeStatus()
	g.touch(now)
	return nil
}

func (g *Graph) SetPaused(paused bool, now time.Time) {
	if g.Paused != paused {
		g.Paused = paused
		g.touch(now)
	}
}

// ParentCommits returns the git commit SHAs of direct dependencies that
// produced a worktree commit, in dependency declaration order.
func (g *Graph) ParentCommits(id string) []string {
	n, ok := g.nodes[id]
	if !ok {
		return nil
	}
	var commits []string
	seen := make(map[string]struct{})
	for _, dep := range n.Spec.DependsOn {
		if c := g.nodes[dep].Output.Commit; c != "" {
			if _, dup := seen[c]; !dup {
				seen[c] = struct{}{}
				commits = append(commits, c)
			}
		}
	}
	return commits
}

// TerminalWorktreeCommits returns the commit SHAs of completed worktree nodes
// that have no completed worktree descendants (i.e. the commits to auto-apply).
func (g *Graph) TerminalWorktreeCommits() []string {
	hasWorktreeChild := make(map[string]bool)
	for _, id := range g.order {
		n := g.nodes[id]
		if n.Status != StatusCompleted || n.Output.Commit == "" {
			continue
		}
		for _, dep := range n.Spec.DependsOn {
			hasWorktreeChild[dep] = true
		}
	}
	var commits []string
	seen := make(map[string]struct{})
	for _, id := range g.order {
		n := g.nodes[id]
		if n.Status != StatusCompleted || n.Output.Commit == "" || hasWorktreeChild[id] {
			continue
		}
		if _, dup := seen[n.Output.Commit]; !dup {
			seen[n.Output.Commit] = struct{}{}
			commits = append(commits, n.Output.Commit)
		}
	}
	return commits
}

func (g *Graph) FormatUpstreamContext(id string) string {
	n, ok := g.nodes[id]
	if !ok || len(n.Spec.DependsOn) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<upstream_results>\n")
	for _, depID := range n.Spec.DependsOn {
		dep := g.nodes[depID]
		fmt.Fprintf(&b, "<node id=%q title=%q kind=%q status=%q", dep.Spec.ID, dep.Spec.Title, dep.Spec.Kind, dep.Status)
		if dep.Output.Commit != "" {
			fmt.Fprintf(&b, " commit=%q", dep.Output.Commit)
		}
		if dep.Output.ExitCode != nil {
			fmt.Fprintf(&b, " exit_code=%d", *dep.Output.ExitCode)
		}
		b.WriteString(">\n")
		if dep.Output.DiffStat != "" {
			b.WriteString("Diff stat:\n")
			b.WriteString(dep.Output.DiffStat)
			if !strings.HasSuffix(dep.Output.DiffStat, "\n") {
				b.WriteByte('\n')
			}
		}
		if dep.Output.Summary != "" {
			b.WriteString(dep.Output.Summary)
			if !strings.HasSuffix(dep.Output.Summary, "\n") {
				b.WriteByte('\n')
			}
		}
		b.WriteString("</node>\n")
	}
	b.WriteString("</upstream_results>\n")
	res := b.String()
	if len(res) > MaxUpstreamPromptSize {
		res = res[:MaxUpstreamPromptSize] + "\n...[truncated]\n</upstream_results>\n"
	}
	return res
}

func (g *Graph) Snapshot() Snapshot {
	nodes := make([]NodeState, 0, len(g.order))
	for _, id := range g.order {
		nodes = append(nodes, cloneNodeState(*g.nodes[id]))
	}
	return Snapshot{
		ID:           g.ID,
		Name:         g.Name,
		Status:       g.Status,
		Concurrency:  g.Concurrency,
		AutoApply:    g.AutoApply,
		Paused:       g.Paused,
		Applied:      g.Applied,
		ApplyError:   g.ApplyError,
		CleanupError: g.CleanupError,
		BaseCommit:   g.BaseCommit,
		Generation:   g.Generation,
		CreatedAt:    g.CreatedAt,
		UpdatedAt:    g.UpdatedAt,
		Nodes:        nodes,
		Layers:       g.TopologicalLayers(),
	}
}

func (g *Graph) recomputeStatus() {
	anyActive := false
	anyFailed := false
	anyCanceled := false
	for _, id := range g.order {
		switch g.nodes[id].Status {
		case StatusPending, StatusRunning:
			anyActive = true
		case StatusFailed:
			anyFailed = true
		case StatusCanceled:
			anyCanceled = true
		}
	}
	switch {
	case anyActive:
		g.Status = DAGRunning
	case anyFailed:
		g.Status = DAGFailed
	case anyCanceled:
		g.Status = DAGCanceled
	default:
		g.Status = DAGCompleted
	}
}

func (g *Graph) descendants(root string) []string {
	children := make(map[string][]string, len(g.nodes))
	for _, id := range g.order {
		for _, dep := range g.nodes[id].Spec.DependsOn {
			children[dep] = append(children[dep], id)
		}
	}
	seen := make(map[string]bool)
	queue := append([]string(nil), children[root]...)
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		out = append(out, cur)
		queue = append(queue, children[cur]...)
	}
	return out
}

func (g *Graph) touch(now time.Time) {
	g.Generation++
	g.UpdatedAt = now
}

func (g *Graph) recordCleanup(err error) {
	if err == nil {
		return
	}
	if g.CleanupError != "" {
		g.CleanupError += "; "
	}
	g.CleanupError += err.Error()
}

func cloneNodeState(n NodeState) NodeState {
	n.Spec.DependsOn = slices.Clone(n.Spec.DependsOn)
	n.Spec.Tools = slices.Clone(n.Spec.Tools)
	if n.Output.ExitCode != nil {
		code := *n.Output.ExitCode
		n.Output.ExitCode = &code
	}
	return n
}

func BoundText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	half := maxBytes / 2
	return s[:half] + fmt.Sprintf("\n...[omitted %d bytes]...\n", len(s)-maxBytes) + s[len(s)-half:]
}
