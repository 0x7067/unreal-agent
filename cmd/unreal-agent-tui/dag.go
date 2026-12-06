package main

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/unreallabsai/unreal-agent/cmd/internal/dag"
	"github.com/unreallabsai/unreal-agent/cmd/unreal-agent-tui/internal/terminaltext"
)

var dagToggleKey = key.NewBinding(key.WithKeys("ctrl+g"), key.WithHelp("Ctrl+G", "DAG"))

type dagSnapshotMsg struct {
	snap dag.Snapshot
}

type dagActionResult struct {
	snap  dag.Snapshot
	err   error
	label string
}

type dagUI struct {
	runtime     *dag.Runtime
	active      *dag.Snapshot
	open        bool
	inspectOpen bool
	showDiff    bool
	selected    int
}

func (d *dagUI) orderedNodes() []dag.NodeState {
	if d.active == nil {
		return nil
	}
	byID := make(map[string]dag.NodeState, len(d.active.Nodes))
	for _, n := range d.active.Nodes {
		byID[n.Spec.ID] = n
	}
	out := make([]dag.NodeState, 0, len(d.active.Nodes))
	for _, layer := range d.active.Layers {
		for _, id := range layer {
			if n, ok := byID[id]; ok {
				out = append(out, n)
			}
		}
	}
	return out
}

func (d *dagUI) selectedNode() (dag.NodeState, bool) {
	nodes := d.orderedNodes()
	if len(nodes) == 0 {
		return dag.NodeState{}, false
	}
	if d.selected < 0 {
		d.selected = 0
	}
	if d.selected >= len(nodes) {
		d.selected = len(nodes) - 1
	}
	return nodes[d.selected], true
}

func (m *model) applyDAGSnapshot(snap dag.Snapshot) {
	cp := snap
	m.dag.active = &cp
	nodes := m.dag.orderedNodes()
	if len(nodes) == 0 {
		m.dag.selected = 0
	} else if m.dag.selected >= len(nodes) {
		m.dag.selected = len(nodes) - 1
	}
	if m.dag.open && m.dag.inspectOpen {
		m.refreshDAGDetails()
	}
}

func (m *model) handleDAGCommand(rest string) tea.Cmd {
	m.composer.Reset()
	fields, err := splitCommandArgs(rest)
	if err != nil {
		m.append("DAG", err.Error())
		return nil
	}
	if len(fields) == 0 {
		m.dag.open = !m.dag.open
		m.dag.inspectOpen = false
		if m.dag.open {
			m.toolsFocused = false
			m.detailsOpen = false
			m.composer.Blur()
		} else {
			return m.composer.Focus()
		}
		m.resize()
		return nil
	}
	if m.dag.runtime == nil {
		m.append("DAG", "DAG runtime is not configured.")
		return nil
	}
	dagID := ""
	if m.dag.active != nil {
		dagID = m.dag.active.ID
	}
	switch fields[0] {
	case "pause":
		return m.runDAGAction("pause", func() (dag.Snapshot, error) {
			return m.dag.runtime.SetPaused(dagID, true)
		})
	case "resume":
		return m.runDAGAction("resume", func() (dag.Snapshot, error) {
			return m.dag.runtime.SetPaused(dagID, false)
		})
	case "cancel":
		nodeID := ""
		if len(fields) > 1 {
			nodeID = fields[1]
		}
		return m.runDAGAction("cancel", func() (dag.Snapshot, error) {
			return m.dag.runtime.Cancel(dagID, nodeID, "canceled from TUI")
		})
	case "retry":
		if len(fields) < 2 {
			m.append("DAG", "Usage: /dag retry <node_id>")
			return nil
		}
		nodeID := fields[1]
		return m.runDAGAction("retry", func() (dag.Snapshot, error) {
			return m.dag.runtime.Retry(dagID, nodeID, "", "")
		})
	default:
		m.append("DAG", "Usage: /dag [pause | resume | cancel [node_id] | retry <node_id>]")
		return nil
	}
}

func (m *model) runDAGAction(label string, fn func() (dag.Snapshot, error)) tea.Cmd {
	return func() tea.Msg {
		snap, err := fn()
		return dagActionResult{snap: snap, err: err, label: label}
	}
}

func (m *model) dagKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	if key.Matches(msg, dagToggleKey) {
		m.selection = textSelection{}
		m.dag.open = !m.dag.open
		m.dag.inspectOpen = false
		if m.dag.open {
			m.toolsFocused = false
			m.detailsOpen = false
			m.composer.Blur()
			m.resize()
			return true, nil
		}
		cmd := m.composer.Focus()
		m.resize()
		return true, cmd
	}
	if !m.dag.open || key.Matches(msg, quitKey) {
		return false, nil
	}
	if m.dag.inspectOpen {
		switch {
		case key.Matches(msg, backKey):
			m.dag.inspectOpen = false
			m.resize()
			return true, nil
		case key.Matches(msg, focusKey):
			m.dag.inspectOpen = false
			m.dag.open = false
			cmd := m.composer.Focus()
			m.resize()
			return true, cmd
		case msg.String() == "d":
			m.dag.showDiff = !m.dag.showDiff
			m.refreshDAGDetails()
			return true, nil
		default:
			var cmd tea.Cmd
			m.details, cmd = m.details.Update(msg)
			return true, cmd
		}
	}
	nodes := m.dag.orderedNodes()
	switch msg.String() {
	case "esc", "tab":
		m.dag.open = false
		cmd := m.composer.Focus()
		m.resize()
		return true, cmd
	case "up", "k":
		if len(nodes) > 0 {
			m.dag.selected = max(0, m.dag.selected-1)
		}
		return true, nil
	case "down", "j":
		if len(nodes) > 0 {
			m.dag.selected = min(len(nodes)-1, m.dag.selected+1)
		}
		return true, nil
	case "enter":
		if len(nodes) > 0 {
			m.dag.inspectOpen = true
			m.dag.showDiff = false
			m.refreshDAGDetails()
			m.details.GotoTop()
			m.resize()
		}
		return true, nil
	case "d":
		if len(nodes) > 0 {
			m.dag.inspectOpen = true
			m.dag.showDiff = true
			m.refreshDAGDetails()
			m.details.GotoTop()
			m.resize()
		}
		return true, nil
	case "c":
		if node, ok := m.dag.selectedNode(); ok && m.dag.runtime != nil && m.dag.active != nil {
			dagID := m.dag.active.ID
			return true, m.runDAGAction("cancel "+node.Spec.ID, func() (dag.Snapshot, error) {
				return m.dag.runtime.Cancel(dagID, node.Spec.ID, "canceled from TUI")
			})
		}
		return true, nil
	case "r":
		if node, ok := m.dag.selectedNode(); ok && m.dag.runtime != nil && m.dag.active != nil {
			dagID := m.dag.active.ID
			return true, m.runDAGAction("retry "+node.Spec.ID, func() (dag.Snapshot, error) {
				return m.dag.runtime.Retry(dagID, node.Spec.ID, "", "")
			})
		}
		return true, nil
	case "p":
		if m.dag.runtime != nil && m.dag.active != nil {
			dagID := m.dag.active.ID
			nextPaused := !m.dag.active.Paused
			label := "pause"
			if !nextPaused {
				label = "resume"
			}
			return true, m.runDAGAction(label, func() (dag.Snapshot, error) {
				return m.dag.runtime.SetPaused(dagID, nextPaused)
			})
		}
		return true, nil
	}
	return true, nil
}

func (m model) dagStatusBadge() string {
	if m.dag.active == nil {
		return ""
	}
	snap := m.dag.active
	done, running, failed := 0, 0, 0
	for _, n := range snap.Nodes {
		switch n.Status {
		case dag.StatusCompleted:
			done++
		case dag.StatusRunning:
			running++
		case dag.StatusFailed:
			failed++
		}
	}
	total := len(snap.Nodes)
	switch {
	case snap.ApplyError != "":
		return textStyle(m.theme.StatusError).Render(fmt.Sprintf("DAG %d/%d apply conflict", done, total))
	case snap.Paused:
		return textStyle(m.theme.Warning).Render(fmt.Sprintf("DAG %d/%d paused", done, total))
	case snap.Status == dag.DAGRunning:
		return textStyle(m.theme.StatusAccent).Render(fmt.Sprintf("DAG %d/%d (%d running)", done, total, running))
	case snap.Status == dag.DAGFailed:
		return textStyle(m.theme.StatusError).Render(fmt.Sprintf("DAG %d/%d (%d failed)", done, total, failed))
	case snap.Status == dag.DAGCanceled:
		return textStyle(m.theme.Muted).Render(fmt.Sprintf("DAG %d/%d canceled", done, total))
	case snap.Applied:
		return textStyle(m.theme.Success).Render(fmt.Sprintf("DAG %d/%d applied ✓", done, total))
	default:
		return textStyle(m.theme.Success).Render(fmt.Sprintf("DAG %d/%d done ✓", done, total))
	}
}

func (m model) dagPane(width, height int) string {
	innerWidth := max(1, width-4)
	if m.dag.active == nil {
		body := textStyle(m.theme.Muted).Render("No task DAG has been started yet.\n\nAsk the agent to decompose a task into a DAG, or press Esc / Ctrl+G to return.")
		return m.renderDAGFrame("Task DAG", "Ctrl+G close", body, width, height)
	}
	snap := m.dag.active
	byID := make(map[string]dag.NodeState, len(snap.Nodes))
	for _, n := range snap.Nodes {
		byID[n.Spec.ID] = n
	}

	var rows []string
	header := fmt.Sprintf("%s (%s) · %s · concurrency %d", snap.Name, snap.ID, snap.Status, snap.Concurrency)
	if snap.Paused {
		header += " · PAUSED"
	}
	if snap.Applied {
		header += " · auto-applied ✓"
	}
	rows = append(rows, textStyle(m.theme.Accent).Bold(true).Render(ansi.Truncate(header, innerWidth, "…")))
	if snap.ApplyError != "" {
		rows = append(rows, textStyle(m.theme.Error).Render(ansi.Truncate("Auto-apply conflict: "+snap.ApplyError, innerWidth, "…")))
	}
	rows = append(rows, "")

	flatIdx := 0
	for layerIdx, layer := range snap.Layers {
		rows = append(rows, textStyle(m.theme.Hint).Render(fmt.Sprintf("Layer %d", layerIdx+1)))
		for _, id := range layer {
			n, ok := byID[id]
			if !ok {
				continue
			}
			icon, iconColor := dagNodeIcon(n.Status, m.theme)
			iso := "ro"
			if n.Spec.Isolation == dag.IsolationWorktree {
				iso = "wt"
			}
			elapsed := ""
			if !n.StartedAt.IsZero() {
				end := n.FinishedAt
				if end.IsZero() {
					end = time.Now()
				}
				elapsed = fmt.Sprintf(" %s", end.Sub(n.StartedAt).Truncate(100*time.Millisecond))
			}
			extra := ""
			if n.Activity != "" {
				extra = " · " + singleLine(n.Activity)
			} else if n.Output.Error != "" {
				extra = " · " + singleLine(n.Output.Error)
			} else if n.Output.DiffStat != "" {
				extra = " · " + singleLine(n.Output.DiffStat)
			}
			line := fmt.Sprintf("  %s %-14s [%s/%s]%s%s", icon, n.Spec.ID, n.Spec.Kind, iso, elapsed, extra)
			line = ansi.Truncate(terminaltext.Clean(line), innerWidth, "…")
			if flatIdx == m.dag.selected {
				rows = append(rows, textStyle(m.theme.SurfaceForeground).Background(lipgloss.Color(m.theme.Surface)).Bold(true).Width(innerWidth).Render(line))
			} else {
				rows = append(rows, textStyle(iconColor).Render(line))
			}
			flatIdx++
		}
	}

	content := strings.Join(rows, "\n")
	hint := "↑/↓ select · Enter inspect · d diff · c cancel · r retry · p pause · Esc back"
	return m.renderDAGFrame("Task DAG", hint, content, width, height)
}

func (m model) renderDAGFrame(title, hint, content string, width, height int) string {
	bodyHeight := max(1, height-2)
	body := renderSurface(textStyle(m.theme.Foreground).Background(lipgloss.Color(m.theme.Background)).Width(max(1, width-2)).Height(bodyHeight).Padding(0, 1), content)
	if m.theme.Delimiter != "" {
		return m.framedPane(title, hint, body, m.theme.Background, width)
	}
	return m.heading(title, hint, m.theme.Background, m.theme.Accent, m.theme.Hint, width) + "\n" + body
}

func (m *model) refreshDAGDetails() {
	node, ok := m.dag.selectedNode()
	if !ok {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Node:       %s (%s)\n", node.Spec.ID, node.Spec.Title)
	fmt.Fprintf(&b, "Kind:       %s · Isolation: %s · Status: %s (attempt %d)\n", node.Spec.Kind, node.Spec.Isolation, node.Status, node.Attempt)
	if len(node.Spec.DependsOn) > 0 {
		fmt.Fprintf(&b, "Depends on: %s\n", strings.Join(node.Spec.DependsOn, ", "))
	}
	if node.Output.Commit != "" {
		fmt.Fprintf(&b, "Commit:     %s\n", node.Output.Commit)
	}
	if node.Output.DiffStat != "" {
		fmt.Fprintf(&b, "Diff stat:  %s\n", singleLine(node.Output.DiffStat))
	}
	b.WriteByte('\n')
	if m.dag.showDiff {
		b.WriteString("=== Git Diff ===\n")
		if node.Output.Diff != "" {
			b.WriteString(terminaltext.Clean(node.Output.Diff))
		} else {
			b.WriteString("(no diff recorded for this node)")
		}
	} else {
		if node.Spec.Kind == dag.KindAgent {
			b.WriteString("=== Prompt ===\n")
			b.WriteString(terminaltext.Clean(node.Spec.Prompt))
		} else {
			b.WriteString("=== Command ===\n")
			b.WriteString(terminaltext.Clean(node.Spec.Command))
		}
		b.WriteString("\n\n=== Output ===\n")
		switch {
		case node.Output.Error != "":
			b.WriteString("Error: " + terminaltext.Clean(node.Output.Error) + "\n")
			if node.Output.Summary != "" {
				b.WriteString("\n" + terminaltext.Clean(node.Output.Summary))
			}
		case node.Output.Summary != "":
			b.WriteString(terminaltext.Clean(node.Output.Summary))
		case node.Activity != "":
			b.WriteString("Live activity: " + terminaltext.Clean(node.Activity))
		default:
			b.WriteString("(no output yet)")
		}
	}
	rendered := renderSurface(textStyle(m.theme.Foreground).Background(lipgloss.Color(m.theme.Background)).Width(max(1, m.details.Width())).Padding(0, 1), b.String())
	m.details.SetContent(rendered)
}

func (m model) dagHelpBindings() []key.Binding {
	if m.dag.inspectOpen {
		return []key.Binding{
			scrollKey,
			key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "toggle diff")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("Esc", "DAG list")),
			quitKey,
		}
	}
	return []key.Binding{
		key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "select")),
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("Enter", "inspect")),
		key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "diff")),
		key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "cancel")),
		key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "retry")),
		key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "pause/resume")),
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("Esc", "close")),
	}
}

func dagNodeIcon(status dag.NodeStatus, t theme) (string, string) {
	switch status {
	case dag.StatusPending:
		return "○", t.Muted
	case dag.StatusRunning:
		return "⠋", t.Warning
	case dag.StatusCompleted:
		return "✓", t.Success
	case dag.StatusFailed:
		return "✗", t.Error
	case dag.StatusCanceled, dag.StatusSkipped:
		return "⊘", t.Muted
	default:
		return "·", t.Muted
	}
}
