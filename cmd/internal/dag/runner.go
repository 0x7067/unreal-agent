package dag

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/coordinator"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/bash"
	"github.com/unreallabsai/unreal-agent/harness/tool/viewimage"
)

type NodeExecRequest struct {
	DAGID           string
	Node            NodeSpec
	WorkDir         string
	BaseCommit      string
	UpstreamContext string
	UpstreamEnv     []string
	MergedConflict  bool
	OutputDir       string
	OnActivity      func(string)
}

type NodeExecutor interface {
	Execute(ctx context.Context, req NodeExecRequest) (NodeOutput, error)
}

type MultiExecutor struct {
	Shell NodeExecutor
	Agent NodeExecutor
}

func (m MultiExecutor) Execute(ctx context.Context, req NodeExecRequest) (NodeOutput, error) {
	switch req.Node.Kind {
	case KindShell:
		if m.Shell == nil {
			return NodeOutput{Error: "shell executor is not configured"}, errors.New("shell executor is not configured")
		}
		return m.Shell.Execute(ctx, req)
	case KindAgent:
		if m.Agent == nil {
			return NodeOutput{Error: "agent executor is not configured"}, errors.New("agent executor is not configured")
		}
		return m.Agent.Execute(ctx, req)
	default:
		err := fmt.Errorf("unsupported node kind %q", req.Node.Kind)
		return NodeOutput{Error: err.Error()}, err
	}
}

// ShellExecutor runs shell nodes directly via the configured shell.
type ShellExecutor struct {
	Shell string
}

func (e ShellExecutor) Execute(ctx context.Context, req NodeExecRequest) (NodeOutput, error) {
	shell := strings.TrimSpace(e.Shell)
	if shell == "" {
		shell = "/bin/sh"
	}
	if req.OnActivity != nil {
		req.OnActivity("$ " + firstLine(req.Node.Command))
	}
	cmd := exec.CommandContext(ctx, shell, "-c", req.Node.Command)
	cmd.Dir = req.WorkDir
	cmd.Env = append(os.Environ(), req.UpstreamEnv...)

	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	raw := buf.String()
	outputPath := ""
	var writeErr error
	if req.OutputDir != "" {
		if writeErr = os.MkdirAll(req.OutputDir, 0o700); writeErr == nil {
			outputPath = filepath.Join(req.OutputDir, sanitizePathPart(req.Node.ID)+".log")
			writeErr = os.WriteFile(outputPath, []byte(raw), 0o600)
		}
	}

	out := NodeOutput{
		Summary:    BoundText(strings.TrimSpace(raw), MaxSummaryBytes),
		ExitCode:   &exitCode,
		OutputPath: outputPath,
	}
	if err != nil {
		out.Error = fmt.Sprintf("command exited with code %d: %v", exitCode, err)
		return out, errors.Join(err, writeErr)
	}
	if writeErr != nil {
		out.Error = writeErr.Error()
		return out, writeErr
	}
	return out, nil
}

// AgentExecutorConfig configures child Coordinator execution for agent nodes.
type AgentExecutorConfig struct {
	LLM      llm.Adapter
	Model    llm.Model
	Shell    string
	StateDir string
	Skills   []tool.Skill
}

// AgentExecutor runs an agent node as a scoped child Coordinator session with
// its own isolated session store and without the DAG tool (preventing recursion).
type AgentExecutor struct {
	cfg AgentExecutorConfig
}

func NewAgentExecutor(cfg AgentExecutorConfig) *AgentExecutor {
	return &AgentExecutor{cfg: cfg}
}

func (e *AgentExecutor) Execute(ctx context.Context, req NodeExecRequest) (NodeOutput, error) {
	if e.cfg.LLM == nil {
		err := errors.New("agent executor has no LLM adapter configured")
		return NodeOutput{Error: err.Error()}, err
	}
	shell := strings.TrimSpace(e.cfg.Shell)
	if shell == "" {
		shell = "/bin/sh"
	}
	sessionDir := filepath.Join(req.OutputDir, "session-"+sanitizePathPart(req.Node.ID)+"-"+uuid.New().String()[:8])
	opDir := filepath.Join(sessionDir, "operations")
	if err := os.MkdirAll(opDir, 0o700); err != nil {
		return NodeOutput{Error: err.Error()}, err
	}
	store, err := localfile.New(sessionDir)
	if err != nil {
		return NodeOutput{Error: err.Error()}, err
	}
	sid := session.ID(uuid.New().String())
	snapshot, err := store.Create(ctx, sid)
	if err != nil {
		return NodeOutput{Error: err.Error()}, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	inputs, err := inbox.New(runCtx, nil)
	if err != nil {
		return NodeOutput{Error: err.Error()}, err
	}
	operations := operation.NewLocalOperationManager(runCtx)
	defer func() {
		cancel()
		for range operations.Updates() {
		}
	}()

	enabled := childEnabledTools(req.Node.Tools, len(e.cfg.Skills) > 0)
	registry := tool.NewRegistry(tool.StaticTranslators{
		Bash:      bash.New(bash.Config{Shell: shell, Directory: req.WorkDir, BaseDirectory: opDir}),
		ViewImage: viewimage.New(viewimage.Config{Directory: req.WorkDir}),
	}, enabled...)
	for _, skill := range e.cfg.Skills {
		if _, err := registry.RegisterSkill(skill); err != nil {
			return NodeOutput{Error: err.Error()}, err
		}
	}

	builder := contextbuilder.NewBuilder(e.cfg.Skills...)
	builder.SetSystemPrompt(childSystemPrompt(req))
	builder.SetModel(e.cfg.Model)
	for _, def := range registry.StaticDefinitions() {
		builder.AddTool(def.Tool)
	}

	settingsPayload, err := json.Marshal(inbox.ControlMessage{
		Mode: inbox.UpdateSettings,
		Parameters: inbox.Settings{
			Model:               e.cfg.Model.ID,
			CompactionThreshold: new(e.cfg.Model.CompactionThreshold),
			ReasoningEffort:     e.cfg.Model.ReasoningEffort,
		},
	})
	if err != nil {
		return NodeOutput{Error: err.Error()}, err
	}
	if err := inputs.Submit(runCtx, inbox.Input{
		ID: inbox.ID(uuid.New().String()), Kind: inbox.InputControl, Payload: settingsPayload,
	}); err != nil {
		return NodeOutput{Error: err.Error()}, err
	}

	prompt := buildAgentPrompt(req)
	promptPayload, err := json.Marshal(prompt)
	if err != nil {
		return NodeOutput{Error: err.Error()}, err
	}
	if err := inputs.Submit(runCtx, inbox.Input{
		ID: inbox.ID(uuid.New().String()), Kind: inbox.InputExternal, Payload: promptPayload,
	}); err != nil {
		return NodeOutput{Error: err.Error()}, err
	}

	var mu sync.Mutex
	var lastMessage string
	var modelErr string
	var stopErr error
	stopSubmitted := false

	submitStopWhenIdle := func() {
		mu.Lock()
		if stopSubmitted {
			mu.Unlock()
			return
		}
		stopSubmitted = true
		mu.Unlock()
		payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.StopWhenIdle, Reason: "dag node finished"})
		if err != nil {
			mu.Lock()
			stopErr = err
			mu.Unlock()
			return
		}
		if err := inputs.Submit(runCtx, inbox.Input{
			ID: inbox.ID(uuid.New().String()), Kind: inbox.InputControl, Payload: payload,
		}); err != nil {
			mu.Lock()
			stopErr = err
			mu.Unlock()
		}
	}

	obs := store.AddObserver(func(_ session.ID, item sessionstore.Item) {
		resp, ok := item.Data.(sessionstore.ModelResponse)
		if !ok {
			return
		}
		hasToolCalls := false
		var textParts []string
		for _, out := range resp.Response.Output {
			switch v := out.Data.(type) {
			case llm.Message:
				if strings.TrimSpace(v.Text) != "" {
					textParts = append(textParts, v.Text)
				}
			case llm.ToolCall:
				hasToolCalls = true
				if req.OnActivity != nil {
					req.OnActivity(fmt.Sprintf("tool %s", v.Name))
				}
			}
		}
		mu.Lock()
		if len(textParts) > 0 {
			lastMessage = strings.Join(textParts, "\n\n")
		}
		if resp.Response.Failure != nil {
			modelErr = resp.Response.Failure.Message
		}
		mu.Unlock()
		if !hasToolCalls {
			submitStopWhenIdle()
		}
	})
	defer store.RemoveObserver(obs)

	if req.OnActivity != nil {
		req.OnActivity("thinking")
	}

	coord := coordinator.New(coordinator.Dependencies{
		SessionID:             sid,
		Restored:              sessionstore.ResumeState{Snapshot: snapshot},
		Sessions:              store,
		Inbox:                 inputs,
		Operations:            operations,
		Tools:                 registry,
		ContextBuilder:        builder,
		LLM:                   e.cfg.LLM,
		ToolHeartbeatInterval: 10 * time.Minute,
	})
	runErr := coord.Run(runCtx)

	mu.Lock()
	summary := BoundText(strings.TrimSpace(lastMessage), MaxSummaryBytes)
	failure := modelErr
	stopFailure := stopErr
	mu.Unlock()

	outputPath := filepath.Join(sessionDir, "summary.txt")
	writeErr := os.WriteFile(outputPath, []byte(summary), 0o600)

	out := NodeOutput{
		Summary:    summary,
		OutputPath: outputPath,
	}
	if writeErr != nil {
		out.Error = writeErr.Error()
		return out, errors.Join(writeErr, runErr)
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		out.Error = runErr.Error()
		return out, runErr
	}
	if ctx.Err() != nil {
		out.Error = ctx.Err().Error()
		return out, ctx.Err()
	}
	if failure != "" {
		out.Error = failure
		return out, errors.New(failure)
	}
	if stopFailure != nil {
		out.Error = stopFailure.Error()
		return out, stopFailure
	}
	return out, nil
}

func childEnabledTools(requested []string, hasSkills bool) []string {
	if len(requested) == 0 {
		out := []string{tool.BashName, tool.ViewImageName}
		if hasSkills {
			out = append(out, tool.SkillUseName)
		}
		return out
	}
	out := make([]string, 0, len(requested))
	for _, name := range requested {
		switch name {
		case tool.BashName, tool.ViewImageName, tool.SkillUseName:
			out = append(out, name)
		}
	}
	return out
}

func childSystemPrompt(req NodeExecRequest) string {
	var b strings.Builder
	b.WriteString("You are a scoped worker executing one node of a task DAG. ")
	b.WriteString("Complete the assigned task thoroughly and return a concise, concrete summary of what you found or changed.")
	if req.Node.Isolation == IsolationReadOnly {
		b.WriteString(" This node is read-only: do not modify files in the workspace.")
	} else {
		b.WriteString(" You are working in an isolated git worktree; make clean edits directly in the workspace.")
	}
	return b.String()
}

func buildAgentPrompt(req NodeExecRequest) string {
	var b strings.Builder
	if req.UpstreamContext != "" {
		b.WriteString(req.UpstreamContext)
		b.WriteByte('\n')
	}
	if req.MergedConflict {
		b.WriteString("NOTE: Merging multiple upstream worktree branches produced git merge conflicts in this worktree. Inspect `git status` and resolve all conflict markers as part of your task.\n\n")
	}
	b.WriteString(req.Node.Prompt)
	return b.String()
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	if len(s) > 64 {
		return s[:64] + "…"
	}
	return s
}
