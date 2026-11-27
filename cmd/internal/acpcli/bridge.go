package acpcli

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"uuid"

	"github.com/unreallabsai/unreal-agent/cmd/internal/dag"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/bash"
	"github.com/unreallabsai/unreal-agent/harness/tool/viewimage"
)

type callKey struct {
	turnID session.TurnID
	callID string
}

type trackedCall struct {
	call     llm.ToolCall
	toolKind string
	title    string
	rawInput any
}

type opCallInfo struct {
	toolCallID string
	title      string
	rawInput   any
}

// itemBridge translates persisted harness sessionstore.Item events and live
// LLM stream deltas into ACP session/update notifications.
type itemBridge struct {
	sessionID     string
	notify        func(SessionNotification) error
	registry      tool.Registry
	mcp           *mcpSessionManager
	contextWindow int64
	replay        bool

	mu                sync.Mutex
	currentTurnID     session.TurnID
	currentTurnType   session.TurnType
	calls             map[callKey]trackedCall
	opToInfo          map[operation.ID]opCallInfo
	usage             llm.TokenUsage
	hasUsage          bool
	lastStop          llm.StopReason
	lastFailure       *llm.Failure
	sawTextInTurn     bool
	streamedText      bool
	streamedReasoning bool
	err               error
}

func newItemBridge(
	sessionID string,
	notify func(SessionNotification) error,
	registry tool.Registry,
	mcp *mcpSessionManager,
	contextWindow int64,
	replay bool,
) *itemBridge {
	return &itemBridge{
		sessionID:     sessionID,
		notify:        notify,
		registry:      registry,
		mcp:           mcp,
		contextWindow: contextWindow,
		replay:        replay,
		calls:         make(map[callKey]trackedCall),
		opToInfo:      make(map[operation.ID]opCallInfo),
	}
}

func (b *itemBridge) OnStreamDelta(delta llm.StreamDelta) {
	if delta.Text == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil || b.replay || b.currentTurnType == session.TurnCompaction {
		return
	}
	var updateType string
	switch delta.Kind {
	case llm.StreamDeltaReasoning:
		b.streamedReasoning = true
		updateType = "agent_thought_chunk"
	case llm.StreamDeltaText:
		b.streamedText = true
		b.sawTextInTurn = true
		updateType = "agent_message_chunk"
	default:
		return
	}
	if err := b.emit(ContentChunkUpdate{
		SessionUpdate: updateType,
		Content:       ContentBlock{Type: "text", Text: delta.Text},
	}); err != nil {
		b.err = err
	}
}

func (b *itemBridge) IsCompactionTurn() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.currentTurnType == session.TurnCompaction
}

func (b *itemBridge) LookupOperationInfo(opID operation.ID) (toolCallID, title string, rawInput any, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	info, exists := b.opToInfo[opID]
	return info.toolCallID, info.title, info.rawInput, exists
}

func (b *itemBridge) Observe(sessionID session.ID, item sessionstore.Item) {
	if string(sessionID) != b.sessionID {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	if err := b.handleItemLocked(item); err != nil {
		b.err = err
	}
}

func (b *itemBridge) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

func (b *itemBridge) Usage() *Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasUsage {
		return nil
	}
	inTokens := max(0, b.usage.InputTokens)
	outTokens := max(0, b.usage.OutputTokens)
	u := &Usage{
		TotalTokens:  uint64(inTokens + outTokens),
		InputTokens:  uint64(inTokens),
		OutputTokens: uint64(outTokens),
	}
	if b.usage.ReasoningTokens > 0 {
		v := uint64(b.usage.ReasoningTokens)
		u.ThoughtTokens = &v
	}
	if b.usage.CachedInputTokens > 0 {
		v := uint64(b.usage.CachedInputTokens)
		u.CachedReadTokens = &v
	}
	if b.usage.CacheWriteInputTokens > 0 {
		v := uint64(b.usage.CacheWriteInputTokens)
		u.CachedWriteTokens = &v
	}
	return u
}

func (b *itemBridge) FinalState() (llm.StopReason, *llm.Failure) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastStop, b.lastFailure
}

func (b *itemBridge) handleItemLocked(item sessionstore.Item) error {
	switch data := item.Data.(type) {
	case inbox.Input:
		if b.replay && data.Kind == inbox.InputExternal {
			var text string
			if err := json.Unmarshal(data.Payload, &text); err == nil && text != "" {
				return b.emit(ContentChunkUpdate{
					SessionUpdate: "user_message_chunk",
					Content:       ContentBlock{Type: "text", Text: text},
				})
			}
		}
	case session.Turn:
		b.currentTurnID = data.ID
		b.currentTurnType = data.Type
		if data.Type != session.TurnCompaction {
			b.sawTextInTurn = false
			b.streamedText = false
			b.streamedReasoning = false
			b.lastFailure = nil
		}
	case sessionstore.ModelResponse:
		b.accumulateUsageLocked(data.Response.Usage)
		if !b.replay && b.contextWindow > 0 && (data.Response.Usage.InputTokens > 0 || data.Response.Usage.OutputTokens > 0) {
			used := uint64(max(0, data.Response.Usage.InputTokens+data.Response.Usage.OutputTokens))
			if err := b.emit(UsageUpdate{
				SessionUpdate: "usage_update",
				Used:          used,
				Size:          uint64(b.contextWindow),
			}); err != nil {
				return err
			}
		}
		// Never stream internal compaction handoff summaries into the client timeline.
		if b.currentTurnType == session.TurnCompaction && data.TurnID == b.currentTurnID {
			return nil
		}
		b.lastStop = data.Response.Stop
		b.lastFailure = data.Response.Failure
		for _, out := range data.Response.Output {
			switch value := out.Data.(type) {
			case llm.ProviderItem:
				if !b.streamedReasoning && value.Display != nil && value.Display.Kind == llm.ProviderDisplayReasoning && value.Display.Text != "" {
					if err := b.emit(ContentChunkUpdate{
						SessionUpdate: "agent_thought_chunk",
						Content:       ContentBlock{Type: "text", Text: value.Display.Text},
					}); err != nil {
						return err
					}
				}
			case llm.Message:
				if !b.streamedText && value.Role == llm.RoleAssistant && value.Text != "" {
					b.sawTextInTurn = true
					if err := b.emit(ContentChunkUpdate{
						SessionUpdate: "agent_message_chunk",
						Content:       ContentBlock{Type: "text", Text: value.Text},
					}); err != nil {
						return err
					}
				}
			case llm.ToolCall:
				start := b.buildToolCallStart(data.TurnID, value)
				if err := b.emit(start); err != nil {
					return err
				}
			}
		}
		if data.Response.Stop == llm.StopRefused && !b.sawTextInTurn {
			msg := "Model refused the request."
			if data.Response.Failure != nil && strings.TrimSpace(data.Response.Failure.Message) != "" {
				msg = data.Response.Failure.Message
			}
			b.sawTextInTurn = true
			if err := b.emit(ContentChunkUpdate{
				SessionUpdate: "agent_message_chunk",
				Content:       ContentBlock{Type: "text", Text: msg},
			}); err != nil {
				return err
			}
		}
	case sessionstore.ToolCallStatus:
		key := callKey{turnID: data.TurnID, callID: data.CallID}
		if tracked, ok := b.calls[key]; ok {
			acpID := acpToolCallID(data.TurnID, data.CallID)
			for _, op := range data.Operations {
				b.opToInfo[op.ID] = opCallInfo{
					toolCallID: acpID,
					title:      tracked.title,
					rawInput:   tracked.rawInput,
				}
			}
		}
		if !toolCallIsTerminal(data) {
			return nil
		}
		patch := b.buildToolCallPatch(data)
		return b.emit(patch)
	}
	return nil
}

func (b *itemBridge) accumulateUsageLocked(u llm.Usage) {
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.ReasoningTokens == 0 &&
		u.CachedInputTokens == 0 && u.CacheWriteInputTokens == 0 {
		return
	}
	b.hasUsage = true
	b.usage = b.usage.Add(u.TokenUsage)
}

func (b *itemBridge) emit(update any) error {
	if b.notify == nil {
		return nil
	}
	return b.notify(SessionNotification{
		SessionID: b.sessionID,
		Update:    update,
	})
}

func acpToolCallID(turnID session.TurnID, callID string) string {
	return string(turnID) + ":" + callID
}

func toolCallIsTerminal(status sessionstore.ToolCallStatus) bool {
	if status.Status.Error != "" || len(status.Operations) == 0 {
		return true
	}
	for _, op := range status.Operations {
		switch op.Status {
		case operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled:
		default:
			return false
		}
	}
	return true
}

func (b *itemBridge) buildToolCallStart(turnID session.TurnID, call llm.ToolCall) ToolCallStartUpdate {
	kind, title, locations, rawInput := describeToolCall(call, b.mcp)
	key := callKey{turnID: turnID, callID: call.CallID}
	b.calls[key] = trackedCall{
		call:     call,
		toolKind: kind,
		title:    title,
		rawInput: rawInput,
	}
	name := call.Name
	return ToolCallStartUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    acpToolCallID(turnID, call.CallID),
		Title:         title,
		Name:          &name,
		Kind:          kind,
		Status:        "in_progress",
		Locations:     locations,
		RawInput:      rawInput,
	}
}

func (b *itemBridge) buildToolCallPatch(data sessionstore.ToolCallStatus) ToolCallPatchUpdate {
	key := callKey{turnID: data.TurnID, callID: data.CallID}
	tracked, known := b.calls[key]
	if !known {
		tracked = trackedCall{toolKind: "other", title: data.CallID}
	}

	status := "completed"
	outputText, rawOutput, failed := formatToolResult(b.registry, tracked.call.Name, data)
	if failed {
		status = "failed"
	}

	var content []ToolCallContent
	if outputText != "" {
		content = []ToolCallContent{{
			Type:    "content",
			Content: ContentBlock{Type: "text", Text: outputText},
		}}
	}

	return ToolCallPatchUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    acpToolCallID(data.TurnID, data.CallID),
		Kind:          tracked.toolKind,
		Status:        status,
		Content:       content,
		RawOutput:     rawOutput,
	}
}

func describeToolCall(call llm.ToolCall, mcp *mcpSessionManager) (kind, title string, locations []ToolCallLocation, rawInput any) {
	kind = "other"
	title = call.Name
	if title == "" {
		title = call.CallID
	}
	if strings.TrimSpace(call.Arguments) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(call.Arguments), &parsed); err == nil {
			rawInput = parsed
		} else {
			rawInput = call.Arguments
		}
	}

	switch call.Name {
	case tool.BashName:
		kind = "execute"
		var args struct {
			Command string `json:"command"`
		}
		if json.Unmarshal([]byte(call.Arguments), &args) == nil && strings.TrimSpace(args.Command) != "" {
			title = "Bash: " + truncateOneLine(args.Command, 120)
		}
	case tool.ViewImageName:
		kind = "read"
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(call.Arguments), &args) == nil && strings.TrimSpace(args.Path) != "" {
			title = "ViewImage: " + truncateOneLine(args.Path, 120)
			locations = []ToolCallLocation{{Path: args.Path}}
		}
	case tool.SkillUseName:
		kind = "read"
		var args struct {
			Name string `json:"name"`
		}
		if json.Unmarshal([]byte(call.Arguments), &args) == nil && strings.TrimSpace(args.Name) != "" {
			title = "SkillUse: " + truncateOneLine(args.Name, 120)
		}
	case dag.ToolName:
		kind = "other"
		var args struct {
			Action string `json:"action"`
			Name   string `json:"name"`
			NodeID string `json:"node_id"`
		}
		if json.Unmarshal([]byte(call.Arguments), &args) == nil && args.Action != "" {
			parts := []string{"DAG", args.Action}
			if args.Name != "" {
				parts = append(parts, args.Name)
			}
			if args.NodeID != "" {
				parts = append(parts, args.NodeID)
			}
			title = strings.Join(parts, " ")
		}
	default:
		if mcp != nil {
			if binding, ok := mcp.Lookup(call.Name); ok {
				title = binding.serverName + ": " + binding.remoteName
			}
		}
	}
	return kind, title, locations, rawInput
}

func formatToolResult(registry tool.Registry, toolName string, data sessionstore.ToolCallStatus) (text string, rawOutput any, failed bool) {
	if data.Status.Error != "" {
		return data.Status.Error, map[string]any{"error": data.Status.Error}, true
	}
	if registry == nil || toolName == "" {
		return "", nil, false
	}
	translator, exists := registry.Resolve(toolName)
	if !exists {
		return fmt.Sprintf("tool %q is not available", toolName), map[string]any{"error": fmt.Sprintf("tool %q is not available", toolName)}, true
	}
	result, err := translator.TranslateResult(data.CallID, data.Status, data.Operations)
	if err != nil {
		return err.Error(), map[string]any{"error": err.Error()}, true
	}

	switch typed := result.(type) {
	case bash.Result:
		var parts []string
		if typed.Output != nil {
			if typed.Output.Out != "" {
				parts = append(parts, typed.Output.Out)
			}
			if typed.Output.Err != "" {
				parts = append(parts, "Stderr:\n"+typed.Output.Err)
			}
			if typed.Output.ExitCode != 0 {
				parts = append(parts, fmt.Sprintf("Exit code: %d", typed.Output.ExitCode))
				failed = true
			}
			rawOutput = map[string]any{
				"exitCode": typed.Output.ExitCode,
				"stdout":   typed.Output.Out,
				"stderr":   typed.Output.Err,
			}
		}
		if typed.Error != "" {
			parts = append(parts, "Error: "+typed.Error)
			failed = true
			if rawOutput == nil {
				rawOutput = map[string]any{"error": typed.Error}
			}
		}
		return strings.Join(parts, "\n"), rawOutput, failed
	case viewimage.Result:
		if typed.Error != "" {
			return typed.Error, map[string]any{"error": typed.Error}, true
		}
		if typed.Image != nil {
			summary := fmt.Sprintf("Image: %s (%dx%d)", typed.Image.OriginalMIMEType, typed.Image.OriginalWidth, typed.Image.OriginalHeight)
			return summary, map[string]any{
				"mimeType": typed.Image.OriginalMIMEType,
				"width":    typed.Image.OriginalWidth,
				"height":   typed.Image.OriginalHeight,
			}, false
		}
		return "", nil, false
	case tool.SkillUseResult:
		if typed.Error != "" {
			return typed.Error, map[string]any{"error": typed.Error}, true
		}
		content := strings.ToValidUTF8(string(typed.Content), "\uFFFD")
		return content, map[string]any{"content": content}, false
	case dag.ToolResult:
		if typed.Error != "" {
			msg := typed.Error
			if typed.Output != "" {
				msg = typed.Output + "\n\nError: " + typed.Error
			}
			return msg, map[string]any{"output": typed.Output, "error": typed.Error}, true
		}
		return typed.Output, map[string]any{"output": typed.Output}, false
	case mcpToolResult:
		if typed.Error != "" {
			msg := typed.Error
			if typed.Output != "" && typed.Output != typed.Error {
				msg = typed.Output + "\n\nError: " + typed.Error
			}
			return msg, map[string]any{"output": typed.Output, "error": typed.Error}, true
		}
		return typed.Output, map[string]any{"output": typed.Output}, false
	default:
		llmResult := result.ToLLMResult()
		var parts []string
		for _, out := range llmResult.Output {
			if out.Kind == llm.ToolResultText && out.Value != "" {
				parts = append(parts, out.Value)
			}
		}
		joined := strings.Join(parts, "\n")
		return joined, map[string]any{"output": joined}, false
	}
}

func dagSnapshotToPlanUpdate(snap dag.Snapshot) PlanUpdate {
	entries := make([]PlanEntry, 0, len(snap.Nodes))
	for _, node := range snap.Nodes {
		title := node.Spec.Title
		if title == "" {
			title = node.Spec.ID
		}
		content := fmt.Sprintf("[%s] %s", node.Spec.ID, title)
		if node.Activity != "" && node.Status == dag.StatusRunning {
			content += " — " + truncateOneLine(node.Activity, 80)
		} else if node.Output.Error != "" {
			content += " — " + truncateOneLine(node.Output.Error, 80)
		}

		status := "pending"
		priority := "medium"
		switch node.Status {
		case dag.StatusCompleted, dag.StatusSkipped:
			status = "completed"
		case dag.StatusRunning:
			status = "in_progress"
			priority = "high"
		case dag.StatusFailed, dag.StatusCanceled:
			status = "completed"
			priority = "high"
		}
		entries = append(entries, PlanEntry{
			Content:  content,
			Priority: priority,
			Status:   status,
		})
	}
	return PlanUpdate{
		SessionUpdate: "plan",
		Entries:       entries,
	}
}

func truncateOneLine(s string, maxRunes int) string {
	oneLine := strings.Join(strings.Fields(s), " ")
	runes := []rune(oneLine)
	if len(runes) <= maxRunes {
		return oneLine
	}
	return string(runes[:max(0, maxRunes-1)]) + "…"
}

func promptBlocksToText(blocks []ContentBlock, attachDir string) (string, error) {
	if len(blocks) == 0 {
		return "", newRPCError(ErrCodeInvalidParams, "prompt must not be empty")
	}
	var parts []string
	for index, block := range blocks {
		switch block.Type {
		case "text":
			parts = append(parts, block.Text)
		case "resource_link":
			label := block.Name
			if block.Title != nil && *block.Title != "" {
				label = *block.Title
			}
			if label != "" && block.URI != "" {
				parts = append(parts, fmt.Sprintf("[Resource: %s (%s)]", label, block.URI))
			} else if block.URI != "" {
				parts = append(parts, fmt.Sprintf("[Resource: %s]", block.URI))
			}
		case "resource":
			if block.Resource == nil {
				return "", newRPCError(ErrCodeInvalidParams, fmt.Sprintf("prompt[%d].resource must be set", index))
			}
			if block.Resource.Text != nil {
				parts = append(parts, fmt.Sprintf("--- %s ---\n%s", block.Resource.URI, *block.Resource.Text))
			} else if block.Resource.Blob != nil {
				mime := ""
				if block.Resource.MimeType != nil {
					mime = *block.Resource.MimeType
				}
				if strings.HasPrefix(mime, "image/") {
					path, err := writeAttachedImage(attachDir, mime, *block.Resource.Blob)
					if err != nil {
						return "", err
					}
					parts = append(parts, fmt.Sprintf("[Attached image: %s (use ViewImage to inspect)]", path))
				} else {
					parts = append(parts, fmt.Sprintf("[Embedded binary resource: %s (%s)]", block.Resource.URI, mime))
				}
			}
		case "image":
			path, err := writeAttachedImage(attachDir, block.MimeType, block.Data)
			if err != nil {
				return "", err
			}
			parts = append(parts, fmt.Sprintf("[Attached image: %s (use ViewImage to inspect)]", path))
		default:
			return "", newRPCError(ErrCodeInvalidParams, fmt.Sprintf("unsupported prompt block type %q", block.Type))
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func writeAttachedImage(attachDir, mimeType, encoded string) (string, error) {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", newRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid base64 image data: %v", err))
	}
	if err := os.MkdirAll(attachDir, 0o700); err != nil {
		return "", fmt.Errorf("create attachment directory: %w", err)
	}
	ext := ".bin"
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png":
		ext = ".png"
	case "image/jpeg", "image/jpg":
		ext = ".jpg"
	case "image/webp":
		ext = ".webp"
	case "image/tiff":
		ext = ".tiff"
	case "image/bmp":
		ext = ".bmp"
	}
	path := filepath.Join(attachDir, uuid.New().String()+ext)
	if err := os.WriteFile(path, decoded, 0o600); err != nil {
		return "", fmt.Errorf("write image attachment: %w", err)
	}
	return path, nil
}

func systemPromptFromRequest(base string, req *SystemPrompt) (string, *RPCError) {
	if req == nil {
		return base, nil
	}
	var parts []string
	for i, block := range req.Content {
		if block.Type != "text" {
			return "", newRPCError(ErrCodeInvalidParams, fmt.Sprintf("systemPrompt.content[%d] must have type \"text\"", i))
		}
		parts = append(parts, block.Text)
	}
	custom := strings.Join(parts, "\n\n")
	switch req.Mode {
	case "replace":
		return custom, nil
	case "append", "":
		if custom == "" {
			return base, nil
		}
		if base == "" {
			return custom, nil
		}
		return base + "\n\n" + custom, nil
	default:
		return "", newRPCError(ErrCodeInvalidParams, fmt.Sprintf("unsupported systemPrompt.mode %q", req.Mode))
	}
}

type streamingAdapter struct {
	inner            llm.Adapter
	onDelta          llm.StreamObserver
	isCompactionTurn func() bool
}

func (a streamingAdapter) Respond(ctx context.Context, req llm.Request, opts llm.RequestOptions) (llm.Response, error) {
	if a.onDelta != nil && (a.isCompactionTurn == nil || !a.isCompactionTurn()) {
		ctx = llm.WithStreamObserver(ctx, a.onDelta)
	}
	return a.inner.Respond(ctx, req, opts)
}

// permissionOperationManager wraps an operation.Manager to request ACP
// session/request_permission before running shell operations in "ask" mode.
type permissionOperationManager struct {
	ctx       context.Context
	sessionID string
	inner     operation.Manager
	bridge    *itemBridge
	ask       func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, error)
	updates   chan operation.Operation
	wg        sync.WaitGroup

	mu          sync.Mutex
	allowAlways bool
	pending     map[operation.ID]context.CancelFunc
}

var _ operation.Manager = (*permissionOperationManager)(nil)

func newPermissionOperationManager(
	ctx context.Context,
	sessionID string,
	inner operation.Manager,
	bridge *itemBridge,
	ask func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, error),
) *permissionOperationManager {
	mgr := &permissionOperationManager{
		ctx:       ctx,
		sessionID: sessionID,
		inner:     inner,
		bridge:    bridge,
		ask:       ask,
		updates:   make(chan operation.Operation, 16),
		pending:   make(map[operation.ID]context.CancelFunc),
	}
	mgr.wg.Go(func() {
		for up := range inner.Updates() {
			select {
			case mgr.updates <- up:
			case <-ctx.Done():
			}
		}
	})
	go func() {
		mgr.wg.Wait()
		close(mgr.updates)
	}()
	return mgr
}

func (m *permissionOperationManager) Updates() <-chan operation.Operation {
	return m.updates
}

func (m *permissionOperationManager) Add(op operation.Operation) error {
	if op.Type != operation.TypeShell {
		return m.inner.Add(op)
	}
	m.mu.Lock()
	allowed := m.allowAlways
	m.mu.Unlock()
	if allowed {
		return m.inner.Add(op)
	}

	state, err := operation.DecodeShellState(op)
	if err != nil {
		return m.inner.Add(op)
	}

	toolCallID := string(op.ID)
	title := "Bash: " + truncateOneLine(state.Input.Command, 120)
	var rawInput any = map[string]any{"command": state.Input.Command}
	if m.bridge != nil {
		if id, callTitle, callInput, ok := m.bridge.LookupOperationInfo(op.ID); ok {
			toolCallID = id
			if callTitle != "" {
				title = callTitle
			}
			if callInput != nil {
				rawInput = callInput
			}
		}
	}

	opCtx, cancel := context.WithCancel(m.ctx)
	m.mu.Lock()
	m.pending[op.ID] = cancel
	m.mu.Unlock()

	m.wg.Go(func() {
		defer func() {
			cancel()
			m.mu.Lock()
			delete(m.pending, op.ID)
			m.mu.Unlock()
		}()

		resp, err := m.ask(opCtx, RequestPermissionRequest{
			SessionID: m.sessionID,
			ToolCall: ToolCallPatchUpdate{
				ToolCallID: toolCallID,
				Kind:       "execute",
				Status:     "pending",
				Title:      &title,
				RawInput:   rawInput,
			},
			Options: []PermissionOption{
				{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{OptionID: "allow_always", Name: "Allow for session", Kind: "allow_always"},
				{OptionID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		})
		if err != nil {
			if opCtx.Err() != nil {
				m.emitRejected(op, operation.StatusCanceled, "shell operation canceled")
			} else {
				m.emitRejected(op, operation.StatusFailed, fmt.Sprintf("permission request failed: %v", err))
			}
			return
		}
		if resp.Outcome.Outcome != "selected" {
			m.emitRejected(op, operation.StatusCanceled, "permission request cancelled")
			return
		}
		switch resp.Outcome.OptionID {
		case "allow_always":
			m.mu.Lock()
			m.allowAlways = true
			m.mu.Unlock()
			fallthrough
		case "allow_once":
			if addErr := m.inner.Add(op); addErr != nil && opCtx.Err() == nil {
				m.emitRejected(op, operation.StatusFailed, addErr.Error())
			}
		default:
			m.emitRejected(op, operation.StatusFailed, "permission denied by user")
		}
	})
	return nil
}

func (m *permissionOperationManager) Cancel(id operation.ID, reason string) error {
	m.mu.Lock()
	cancel := m.pending[id]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		return nil
	}
	return m.inner.Cancel(id, reason)
}

func (m *permissionOperationManager) emitRejected(op operation.Operation, status operation.Status, reason string) {
	state, err := operation.DecodeShellState(op)
	if err == nil {
		state.TerminalError = reason
		if encoded, marshalErr := json.Marshal(state); marshalErr == nil {
			op.State = encoded
		}
	}
	op.Status = status
	select {
	case m.updates <- op:
	case <-m.ctx.Done():
	}
}
