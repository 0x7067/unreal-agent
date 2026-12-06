package main

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/unreallabsai/unreal-agent/cmd/internal/dag"
)

func TestDAGCommandKeepsQuotedNodeID(t *testing.T) {
	ctx := context.Background()
	rt := dag.NewRuntime(ctx, dag.RuntimeConfig{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		Shell:     "/bin/sh",
	})
	defer rt.Close()
	snap, err := rt.Start(ctx, dag.StartRequest{
		Name:  "quoted",
		Nodes: []dag.NodeSpec{{ID: "only", Kind: dag.KindShell, Command: "true"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	th, err := loadTheme(defaultTheme)
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(ctx, nil, nil, "/workspace", "/runs", options{provider: "test", model: "m", effort: "low", theme: th})
	m.dag.runtime = rt
	m.dag.active = &snap
	cmd := m.handleDAGCommand(`retry "missing node"`)
	if cmd == nil {
		t.Fatal("expected a DAG action")
	}
	msg, ok := cmd().(dagActionResult)
	if !ok {
		t.Fatalf("result type %T", cmd())
	}
	if msg.err == nil || !strings.Contains(msg.err.Error(), "missing node") {
		t.Fatalf("quoted node id was not kept: %v", msg.err)
	}
}

func TestTUIDAGPanelNavigationInspectAndControls(t *testing.T) {
	ctx := context.Background()
	rt := dag.NewRuntime(ctx, dag.RuntimeConfig{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		Shell:     "/bin/sh",
	})
	defer rt.Close()

	snap, err := rt.Start(ctx, dag.StartRequest{
		Name: "ui-test",
		Nodes: []dag.NodeSpec{
			{ID: "first", Kind: dag.KindShell, Command: "echo hello"},
			{ID: "second", Kind: dag.KindShell, DependsOn: []string{"first"}, Command: "exit 1"},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	failed, err := rt.Wait(ctx, snap.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}

	th, err := loadTheme(defaultTheme)
	if err != nil {
		t.Fatalf("loadTheme: %v", err)
	}
	m := newModel(ctx, nil, nil, "/workspace", "/runs", options{provider: "test", model: "m", effort: "low", theme: th})
	m.dag.runtime = rt
	m.width, m.height = 110, 32
	m.resize()

	// Receive live snapshot.
	updated, _ := m.Update(dagSnapshotMsg{snap: failed})
	m = updated.(model)
	if badge := m.dagStatusBadge(); !strings.Contains(badge, "1/2") || !strings.Contains(badge, "failed") {
		t.Fatalf("unexpected badge: %q", badge)
	}

	// Open DAG panel via Ctrl+G.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = updated.(model)
	if !m.dag.open {
		t.Fatal("expected Ctrl+G to open DAG panel")
	}
	view := m.View().Content
	if !strings.Contains(view, "ui-test") || !strings.Contains(view, "first") || !strings.Contains(view, "second") {
		t.Fatalf("DAG panel missing nodes:\n%s", view)
	}

	// Move selection down to "second" and inspect it.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = updated.(model)
	if m.dag.selected != 1 {
		t.Fatalf("selected = %d, want 1", m.dag.selected)
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(model)
	if !m.dag.inspectOpen {
		t.Fatal("expected Enter to open node inspector")
	}

	// Esc returns to DAG list, Esc again closes DAG panel.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = updated.(model)
	if m.dag.inspectOpen || !m.dag.open {
		t.Fatalf("unexpected state after first Esc: open=%v inspect=%v", m.dag.open, m.dag.inspectOpen)
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = updated.(model)
	if m.dag.open {
		t.Fatal("expected second Esc to close DAG panel")
	}
}
