package dag

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type fakeToolContext struct {
	specs []operation.Spec
}

func (f *fakeToolContext) Submit(spec operation.Spec) operation.ID {
	f.specs = append(f.specs, spec)
	return operation.ID("op-1")
}

func TestTranslatorAndRemoteJobHandlerRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rt := NewRuntime(ctx, RuntimeConfig{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		Shell:     "/bin/sh",
	})
	defer rt.Close()

	handler := NewRemoteJobHandler(ctx, rt)
	mgr := operation.NewLocalOperationManager(ctx, handler)
	defer func() {
		cancel()
		for range mgr.Updates() {
		}
	}()

	tr := NewTranslator()
	tctx := &fakeToolContext{}
	args, err := json.Marshal(map[string]any{
		"action": "start",
		"name":   "smoke",
		"nodes": []map[string]any{
			{"id": "hello", "kind": "shell", "command": "echo hi"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	status := tr.Translate(tctx, llm.ToolCall{CallID: "c1", Name: ToolName, Arguments: string(args)})
	if status.Error != "" || len(status.WaitingFor) != 1 {
		t.Fatalf("unexpected translate status: %+v", status)
	}
	op := operation.Operation{
		ID:              status.WaitingFor[0],
		Type:            tctx.specs[0].Type,
		Version:         tctx.specs[0].Version,
		MaxOutputLength: tctx.specs[0].MaxOutputLength,
		Status:          operation.StatusReady,
		State:           tctx.specs[0].State,
	}
	if err := mgr.Add(op); err != nil {
		t.Fatalf("mgr.Add: %v", err)
	}

	var completed operation.Operation
	select {
	case completed = <-mgr.Updates():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DAG start operation")
	}
	if completed.Status != operation.StatusCompleted {
		t.Fatalf("op status = %s, want completed", completed.Status)
	}
	res, err := tr.TranslateResult("c1", status, []operation.Operation{completed})
	if err != nil {
		t.Fatalf("TranslateResult: %v", err)
	}
	llmRes := res.ToLLMResult()
	if len(llmRes.Output) == 0 || !strings.Contains(llmRes.Output[0].Value, `"name":"smoke"`) {
		t.Fatalf("unexpected LLM result: %+v", llmRes)
	}

	// Verify WrapRegistry exposes DAG without mutating base registry.
	base := tool.NewRegistry(tool.StaticTranslators{}, tool.BashName)
	wrapped := WrapRegistry(base, tr)
	if _, ok := base.Resolve(ToolName); ok {
		t.Fatal("base registry should not resolve DAG")
	}
	if _, ok := wrapped.Resolve(ToolName); !ok {
		t.Fatal("wrapped registry should resolve DAG")
	}
	foundDef := false
	for _, d := range wrapped.StaticDefinitions() {
		if d.Tool.Name == ToolName {
			foundDef = true
		}
	}
	if !foundDef {
		t.Fatal("wrapped registry missing DAG static definition")
	}
}
