package dag

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

const (
	ToolName             = "DAG"
	RemoteJobPlanType    = operation.RemoteJobPlanType("dag")
	RemoteJobPlanVersion = operation.RemoteJobPlanVersion(1)
)

type toolArguments struct {
	Action         string     `json:"action"`
	DAGID          string     `json:"dag_id,omitempty"`
	Name           string     `json:"name,omitempty"`
	Nodes          []NodeSpec `json:"nodes,omitempty"`
	NodeID         string     `json:"node_id,omitempty"`
	Prompt         string     `json:"prompt,omitempty"`
	Command        string     `json:"command,omitempty"`
	Reason         string     `json:"reason,omitempty"`
	Concurrency    int        `json:"concurrency,omitempty"`
	AutoApply      *bool      `json:"auto_apply,omitempty"`
	TimeoutSeconds int        `json:"timeout_seconds,omitempty"`
}

// ToolDefinition returns the model-facing schema for the async supervisor DAG tool.
func ToolDefinition() tool.Definition {
	return tool.Definition{
		Tool: llm.Tool{
			Type: llm.ToolFunction,
			Name: ToolName,
			Description: "Decompose and supervise asynchronous work as a DAG of parallel agent and shell nodes. " +
				"Actions: start (non-blocking launch), status (inspect live state), amend (add/edit pending or failed nodes), " +
				"retry (re-run a failed/canceled node), cancel (stop a node or whole DAG), wait (yield until next milestone). " +
				"Read-only nodes share the workspace; worktree nodes run in isolated git worktrees and auto-apply on clean completion.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []any{"start", "status", "amend", "retry", "cancel", "wait"},
						"description": "Supervisor action to perform.",
					},
					"dag_id": map[string]any{
						"type":        "string",
						"description": "Target DAG ID (optional for status/amend/retry/cancel/wait; defaults to most recent DAG).",
					},
					"name": map[string]any{
						"type":        "string",
						"description": "Short human-readable name for the DAG (for start).",
					},
					"concurrency": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     MaxConcurrency,
						"description": "Maximum concurrently running nodes (default 4).",
					},
					"auto_apply": map[string]any{
						"type":        "boolean",
						"description": "Automatically apply worktree commits to the workspace on clean completion (default true).",
					},
					"nodes": map[string]any{
						"type":        "array",
						"description": "Nodes to create (start) or add/update (amend).",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":         map[string]any{"type": "string", "description": "Unique node ID."},
								"title":      map[string]any{"type": "string", "description": "Short label shown in the TUI."},
								"kind":       map[string]any{"type": "string", "enum": []any{"agent", "shell"}},
								"isolation":  map[string]any{"type": "string", "enum": []any{"read_only", "worktree"}, "description": "read_only (default) or worktree (isolated git worktree)."},
								"depends_on": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"prompt":     map[string]any{"type": "string", "description": "Task instructions for kind=agent."},
								"command":    map[string]any{"type": "string", "description": "Shell command for kind=shell."},
								"tools":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional tool allowlist for kind=agent."},
								"notify":     map[string]any{"type": "boolean", "description": "Wake supervisor immediately when this node completes."},
							},
							"required": []any{"id", "kind"},
						},
					},
					"node_id": map[string]any{
						"type":        "string",
						"description": "Target node ID (for retry or single-node cancel).",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "Optional updated prompt when retrying an agent node.",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "Optional updated command when retrying a shell node.",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Optional reason when canceling.",
					},
					"timeout_seconds": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional timeout in seconds for action=wait.",
					},
				},
				"required": []any{"action"},
			},
		},
	}
}

// Translator translates DAG tool calls into inert RemoteJob operations.
type Translator struct{}

func NewTranslator() tool.Translator { return Translator{} }

func (Translator) Translate(ctx tool.Context, call llm.ToolCall) tool.CallStatus {
	var args toolArguments
	if err := json.Unmarshal([]byte(call.Arguments), &args, json.RejectUnknownMembers(true)); err != nil {
		return tool.CallStatus{Error: fmt.Sprintf("decode DAG arguments: %v", err)}
	}
	if err := validateArguments(args); err != nil {
		return tool.CallStatus{Error: err.Error()}
	}
	data, err := json.Marshal(args)
	if err != nil {
		return tool.CallStatus{Error: fmt.Sprintf("encode DAG plan: %v", err)}
	}
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{
		Type:    RemoteJobPlanType,
		Version: RemoteJobPlanVersion,
		Data:    data,
	})
	if err != nil {
		return tool.CallStatus{Error: fmt.Sprintf("build DAG operation: %v", err)}
	}
	return tool.CallStatus{WaitingFor: []operation.ID{ctx.Submit(spec)}}
}

func (Translator) TranslateResult(callID string, status tool.CallStatus, ops []operation.Operation) (tool.Result, error) {
	if status.Error != "" {
		return ToolResult{CallID: callID, Error: status.Error}, nil
	}
	if len(ops) == 0 {
		return ToolResult{CallID: callID, Error: "DAG operation missing"}, nil
	}
	op := ops[0]
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return ToolResult{CallID: callID, Error: err.Error()}, nil
	}
	if op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled || state.TerminalError != "" {
		errMsg := state.TerminalError
		if errMsg == "" {
			errMsg = fmt.Sprintf("DAG operation %s", op.Status)
		}
		return ToolResult{CallID: callID, Output: state.TerminalResult, Error: errMsg}, nil
	}
	return ToolResult{CallID: callID, Output: state.TerminalResult}, nil
}

type ToolResult struct {
	CallID string
	Output string
	Error  string
}

func (r ToolResult) ToLLMResult() llm.ToolResult {
	text := r.Output
	if r.Error != "" {
		if text != "" {
			text += "\n\nError: " + r.Error
		} else {
			text = "Error: " + r.Error
		}
	}
	return llm.ToolResult{
		CallID: r.CallID,
		Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}},
	}
}

func validateArguments(args toolArguments) error {
	switch args.Action {
	case "start":
		if len(args.Nodes) == 0 {
			return fmt.Errorf("start requires at least one node")
		}
		autoApply := true
		if args.AutoApply != nil {
			autoApply = *args.AutoApply
		}
		_, err := NewGraph("validate", args.Name, args.Nodes, args.Concurrency, autoApply, time.Time{})
		return err
	case "status", "cancel", "wait":
		return nil
	case "amend":
		if len(args.Nodes) == 0 {
			return fmt.Errorf("amend requires nodes")
		}
		for _, spec := range args.Nodes {
			if _, err := normalizeSpec(spec); err != nil {
				return err
			}
		}
		return nil
	case "retry":
		if strings.TrimSpace(args.NodeID) == "" {
			return fmt.Errorf("retry requires node_id")
		}
		return nil
	default:
		return fmt.Errorf("unsupported DAG action %q", args.Action)
	}
}

// RemoteJobHandler connects operation.LocalOperationManager to a DAG Runtime.
type RemoteJobHandler struct {
	ctx     context.Context
	runtime *Runtime
	updates chan operation.Operation

	mu      sync.Mutex
	cancels map[operation.ID]context.CancelFunc
	wg      sync.WaitGroup
}

var _ operation.RemoteJobHandler = (*RemoteJobHandler)(nil)

func NewRemoteJobHandler(ctx context.Context, runtime *Runtime) *RemoteJobHandler {
	return &RemoteJobHandler{
		ctx:     ctx,
		runtime: runtime,
		updates: make(chan operation.Operation, 32),
		cancels: make(map[operation.ID]context.CancelFunc),
	}
}

func (h *RemoteJobHandler) RemoteJobPlanType() operation.RemoteJobPlanType { return RemoteJobPlanType }
func (h *RemoteJobHandler) RemoteJobPlanVersion() operation.RemoteJobPlanVersion {
	return RemoteJobPlanVersion
}
func (h *RemoteJobHandler) RemoteJobUpdates() <-chan operation.Operation { return h.updates }

func (h *RemoteJobHandler) AddRemoteJob(op operation.Operation) error {
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return err
	}
	var args toolArguments
	if err := json.Unmarshal(state.Plan.Data, &args); err != nil {
		return err
	}
	opCtx, opCancel := context.WithCancel(h.ctx)
	h.mu.Lock()
	h.cancels[op.ID] = opCancel
	h.mu.Unlock()

	h.wg.Go(func() {
		defer func() {
			opCancel()
			h.mu.Lock()
			delete(h.cancels, op.ID)
			h.mu.Unlock()
		}()
		snap, execErr := h.dispatch(opCtx, args)
		nextState := state
		status := operation.StatusCompleted
		if execErr != nil {
			if opCtx.Err() != nil {
				status = operation.StatusCanceled
			} else {
				status = operation.StatusFailed
			}
			nextState.TerminalError = execErr.Error()
		} else {
			encoded, err := json.Marshal(snap)
			if err != nil {
				status = operation.StatusFailed
				nextState.TerminalError = err.Error()
			} else {
				nextState.TerminalResult = string(encoded)
			}
		}
		step, err := operation.UpdateRemoteJob(op, nextState, status)
		if err != nil || step.Operation == nil {
			return
		}
		select {
		case h.updates <- *step.Operation:
		case <-h.ctx.Done():
		}
	})
	return nil
}

func (h *RemoteJobHandler) CancelRemoteJob(id operation.ID, _ string) error {
	h.mu.Lock()
	cancel := h.cancels[id]
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (h *RemoteJobHandler) dispatch(ctx context.Context, args toolArguments) (Snapshot, error) {
	switch args.Action {
	case "start":
		return h.runtime.Start(ctx, StartRequest{
			Name:        args.Name,
			Nodes:       args.Nodes,
			Concurrency: args.Concurrency,
			AutoApply:   args.AutoApply,
		})
	case "status":
		return h.runtime.Status(args.DAGID)
	case "amend":
		return h.runtime.Amend(args.DAGID, args.Nodes)
	case "retry":
		return h.runtime.Retry(args.DAGID, args.NodeID, args.Prompt, args.Command)
	case "cancel":
		return h.runtime.Cancel(args.DAGID, args.NodeID, args.Reason)
	case "wait":
		var timeout time.Duration
		if args.TimeoutSeconds > 0 {
			timeout = time.Duration(args.TimeoutSeconds) * time.Second
		}
		return h.runtime.Wait(ctx, args.DAGID, timeout)
	default:
		return Snapshot{}, fmt.Errorf("unsupported DAG action %q", args.Action)
	}
}

// WrapRegistry wraps an upstream tool.Registry to expose the DAG tool without
// modifying any upstream harness/tool files.
func WrapRegistry(base tool.Registry, translator tool.Translator) tool.Registry {
	return &wrappedRegistry{base: base, translator: translator}
}

type wrappedRegistry struct {
	base       tool.Registry
	translator tool.Translator
}

func (w *wrappedRegistry) StaticDefinitions() []tool.Definition {
	defs := w.base.StaticDefinitions()
	return append(defs, ToolDefinition())
}

func (w *wrappedRegistry) Resolve(name string) (tool.Translator, bool) {
	if name == ToolName {
		return w.translator, true
	}
	return w.base.Resolve(name)
}

func (w *wrappedRegistry) RegisterSkill(skill tool.Skill) (tool.RegistrationID, error) {
	return w.base.RegisterSkill(skill)
}

func (w *wrappedRegistry) UnregisterSkill(id tool.RegistrationID) {
	w.base.UnregisterSkill(id)
}

func (w *wrappedRegistry) Skills() []tool.Skill {
	return w.base.Skills()
}
