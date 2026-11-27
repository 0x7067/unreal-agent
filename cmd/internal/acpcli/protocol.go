// Package acpcli implements an Agent Client Protocol (ACP) v1 JSON-RPC 2.0 server over stdio.
package acpcli

import (
	"encoding/json/jsontext"
	"fmt"
)

const (
	// ProtocolVersion is the ACP v1 protocol version integer.
	ProtocolVersion = 1
)

// JSON-RPC 2.0 and ACP error codes.
const (
	ErrCodeParse            = -32700
	ErrCodeInvalidRequest   = -32600
	ErrCodeMethodNotFound   = -32601
	ErrCodeInvalidParams    = -32602
	ErrCodeInternal         = -32603
	ErrCodeRequestCancelled = -32800
	ErrCodeAuthRequired     = -32000
	ErrCodeResourceNotFound = -32002
)

// RPCError represents a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitzero"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("acp error (%d): %s", e.Code, e.Message)
}

func newRPCError(code int, message string) *RPCError {
	return &RPCError{Code: code, Message: message}
}

// Implementation identifies a client or agent implementation.
type Implementation struct {
	Name    string  `json:"name"`
	Title   *string `json:"title,omitzero"`
	Version string  `json:"version"`
}

// InitializeRequest is sent by the client to negotiate capabilities.
type InitializeRequest struct {
	ProtocolVersion    int             `json:"protocolVersion"`
	ClientCapabilities jsontext.Value  `json:"clientCapabilities,omitzero"`
	ClientInfo         *Implementation `json:"clientInfo,omitzero"`
}

// PromptCapabilities describes prompt block types accepted by the agent.
type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

// McpCapabilities describes MCP transport types supported by the agent.
type McpCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

// EmptyCapability represents an enabled optional capability object (`{}`).
type EmptyCapability struct{}

// SessionCapabilities describes supported session lifecycle methods.
type SessionCapabilities struct {
	List                  *EmptyCapability `json:"list,omitzero"`
	Delete                *EmptyCapability `json:"delete,omitzero"`
	Resume                *EmptyCapability `json:"resume,omitzero"`
	Fork                  *EmptyCapability `json:"fork,omitzero"`
	Close                 *EmptyCapability `json:"close,omitzero"`
	AdditionalDirectories *EmptyCapability `json:"additionalDirectories,omitzero"`
	SystemPrompt          *EmptyCapability `json:"systemPrompt,omitzero"`
}

// AgentCapabilities describes capabilities supported by the agent.
type AgentCapabilities struct {
	LoadSession         bool                `json:"loadSession"`
	PromptCapabilities  PromptCapabilities  `json:"promptCapabilities"`
	McpCapabilities     McpCapabilities     `json:"mcpCapabilities"`
	SessionCapabilities SessionCapabilities `json:"sessionCapabilities"`
}

// AuthMethod describes an authentication method offered by the agent.
type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitzero"`
}

// InitializeResponse responds to initialize.
type InitializeResponse struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
	AgentInfo         *Implementation   `json:"agentInfo,omitzero"`
}

// AuthenticateRequest handles client authentication requests.
type AuthenticateRequest struct {
	MethodID string `json:"methodId"`
}

// AuthenticateResponse responds to authenticate.
type AuthenticateResponse struct{}

// SystemPrompt configures session-level instructions.
type SystemPrompt struct {
	Mode    string         `json:"mode"`
	Content []ContentBlock `json:"content"`
}

// NewSessionRequest creates a new agent session.
type NewSessionRequest struct {
	Cwd                   string           `json:"cwd"`
	AdditionalDirectories []string         `json:"additionalDirectories,omitzero"`
	McpServers            []jsontext.Value `json:"mcpServers"`
	SystemPrompt          *SystemPrompt    `json:"systemPrompt,omitzero"`
}

// NewSessionResponse returns session ID and initial selectors.
type NewSessionResponse struct {
	SessionID     string                `json:"sessionId"`
	Modes         *SessionModeState     `json:"modes,omitzero"`
	Models        *SessionModelState    `json:"models,omitzero"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitzero"`
}

// LoadSessionRequest loads and replays an existing session.
type LoadSessionRequest struct {
	SessionID             string           `json:"sessionId"`
	Cwd                   string           `json:"cwd"`
	AdditionalDirectories []string         `json:"additionalDirectories,omitzero"`
	McpServers            []jsontext.Value `json:"mcpServers"`
	SystemPrompt          *SystemPrompt    `json:"systemPrompt,omitzero"`
}

// LoadSessionResponse responds to session/load.
type LoadSessionResponse struct {
	Modes         *SessionModeState     `json:"modes,omitzero"`
	Models        *SessionModelState    `json:"models,omitzero"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitzero"`
}

// ResumeSessionRequest attaches to an existing session without replaying history.
type ResumeSessionRequest struct {
	SessionID             string           `json:"sessionId"`
	Cwd                   string           `json:"cwd"`
	AdditionalDirectories []string         `json:"additionalDirectories,omitzero"`
	McpServers            []jsontext.Value `json:"mcpServers"`
	SystemPrompt          *SystemPrompt    `json:"systemPrompt,omitzero"`
}

// ResumeSessionResponse responds to session/resume.
type ResumeSessionResponse struct {
	Modes         *SessionModeState     `json:"modes,omitzero"`
	Models        *SessionModelState    `json:"models,omitzero"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitzero"`
}

// ForkSessionRequest forks an existing session into a new session.
type ForkSessionRequest struct {
	SessionID             string           `json:"sessionId"`
	Cwd                   string           `json:"cwd"`
	AdditionalDirectories []string         `json:"additionalDirectories,omitzero"`
	McpServers            []jsontext.Value `json:"mcpServers"`
	SystemPrompt          *SystemPrompt    `json:"systemPrompt,omitzero"`
}

// ForkSessionResponse responds to session/fork.
type ForkSessionResponse struct {
	SessionID     string                `json:"sessionId"`
	Modes         *SessionModeState     `json:"modes,omitzero"`
	Models        *SessionModelState    `json:"models,omitzero"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitzero"`
}

// ListSessionsRequest lists persisted sessions.
type ListSessionsRequest struct {
	Cwd    *string `json:"cwd,omitzero"`
	Cursor *string `json:"cursor,omitzero"`
}

// SessionInfo describes one persisted session.
type SessionInfo struct {
	SessionID             string   `json:"sessionId"`
	Cwd                   string   `json:"cwd"`
	AdditionalDirectories []string `json:"additionalDirectories,omitzero"`
	Title                 *string  `json:"title,omitzero"`
	UpdatedAt             *string  `json:"updatedAt,omitzero"`
}

// ListSessionsResponse responds to session/list.
type ListSessionsResponse struct {
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor *string       `json:"nextCursor,omitzero"`
}

// CloseSessionRequest closes an active session handle.
type CloseSessionRequest struct {
	SessionID string `json:"sessionId"`
}

// CloseSessionResponse responds to session/close.
type CloseSessionResponse struct{}

// DeleteSessionRequest permanently deletes a session and its files.
type DeleteSessionRequest struct {
	SessionID string `json:"sessionId"`
}

// DeleteSessionResponse responds to session/delete.
type DeleteSessionResponse struct{}

// SetSessionTitleRequest updates a session's title.
type SetSessionTitleRequest struct {
	SessionID string  `json:"sessionId"`
	Title     *string `json:"title,omitzero"`
}

// SetSessionTitleResponse responds to session/set_title.
type SetSessionTitleResponse struct{}

// SessionConfigOption describes one selectable session option.
type SessionConfigOption struct {
	ID           string                      `json:"id"`
	Name         string                      `json:"name"`
	Description  *string                     `json:"description,omitzero"`
	Category     *string                     `json:"category,omitzero"`
	Type         string                      `json:"type"`
	CurrentValue string                      `json:"currentValue"`
	Options      []SessionConfigSelectOption `json:"options"`
}

// SessionConfigSelectOption is one choice in a select config option.
type SessionConfigSelectOption struct {
	Value       string  `json:"value"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitzero"`
}

// SetSessionConfigOptionRequest updates a session configuration option.
type SetSessionConfigOptionRequest struct {
	SessionID string         `json:"sessionId"`
	ConfigID  string         `json:"configId"`
	Type      string         `json:"type,omitzero"`
	Value     jsontext.Value `json:"value"`
}

// SetSessionConfigOptionResponse returns the updated configuration options.
type SetSessionConfigOptionResponse struct {
	ConfigOptions []SessionConfigOption `json:"configOptions"`
}

// SessionModelState describes available and active models (unstable/legacy ACP field).
type SessionModelState struct {
	CurrentModelID  string      `json:"currentModelId"`
	AvailableModels []ModelInfo `json:"availableModels"`
}

// ModelInfo describes one model entry in SessionModelState.
type ModelInfo struct {
	ModelID     string  `json:"modelId"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitzero"`
}

// SetSessionModelRequest selects a model via the legacy/unstable method.
type SetSessionModelRequest struct {
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

// SetSessionModelResponse responds to session/set_model.
type SetSessionModelResponse struct{}

// SessionModeState describes available and active modes.
type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

// SessionMode describes one selectable session mode.
type SessionMode struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitzero"`
}

// SetSessionModeRequest selects a mode for a session.
type SetSessionModeRequest struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

// SetSessionModeResponse responds to session/set_mode.
type SetSessionModeResponse struct{}

// PromptRequest submits a user turn to a session.
type PromptRequest struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

// StopReason explains why a prompt turn ended.
type StopReason string

const (
	StopReasonEndTurn         StopReason = "end_turn"
	StopReasonMaxTokens       StopReason = "max_tokens"
	StopReasonMaxTurnRequests StopReason = "max_turn_requests"
	StopReasonRefusal         StopReason = "refusal"
	StopReasonCancelled       StopReason = "cancelled"
)

// Usage summarizes token consumption for a prompt turn.
type Usage struct {
	TotalTokens       uint64  `json:"totalTokens"`
	InputTokens       uint64  `json:"inputTokens"`
	OutputTokens      uint64  `json:"outputTokens"`
	ThoughtTokens     *uint64 `json:"thoughtTokens,omitzero"`
	CachedReadTokens  *uint64 `json:"cachedReadTokens,omitzero"`
	CachedWriteTokens *uint64 `json:"cachedWriteTokens,omitzero"`
}

// PromptResponse finishes a session/prompt request.
type PromptResponse struct {
	StopReason StopReason `json:"stopReason"`
	Usage      *Usage     `json:"usage,omitzero"`
}

// CancelNotification cancels the active turn for a session.
type CancelNotification struct {
	SessionID string `json:"sessionId"`
}

// CancelRequestNotification cancels a specific JSON-RPC request (`$/cancel_request`).
type CancelRequestNotification struct {
	RequestID jsontext.Value `json:"requestId"`
}

// SessionNotification is sent by the agent via `session/update`.
type SessionNotification struct {
	SessionID string `json:"sessionId"`
	Update    any    `json:"update"`
}

// ContentChunkUpdate streams text/content chunks for user, agent, or thought updates.
type ContentChunkUpdate struct {
	SessionUpdate string       `json:"sessionUpdate"`
	Content       ContentBlock `json:"content"`
}

// ToolCallLocation identifies a file location touched by a tool call.
type ToolCallLocation struct {
	Path string  `json:"path"`
	Line *uint32 `json:"line,omitzero"`
}

// ToolCallContent wraps content produced by a tool call.
type ToolCallContent struct {
	Type    string       `json:"type"`
	Content ContentBlock `json:"content"`
}

// ToolCallStartUpdate announces a new tool invocation (`sessionUpdate: "tool_call"`).
type ToolCallStartUpdate struct {
	SessionUpdate string             `json:"sessionUpdate"`
	ToolCallID    string             `json:"toolCallId"`
	Title         string             `json:"title"`
	Name          *string            `json:"name,omitzero"`
	Kind          string             `json:"kind,omitzero"`
	Status        string             `json:"status,omitzero"`
	Locations     []ToolCallLocation `json:"locations,omitzero"`
	RawInput      any                `json:"rawInput,omitzero"`
}

// ToolCallPatchUpdate updates an existing tool invocation (`sessionUpdate: "tool_call_update"`).
type ToolCallPatchUpdate struct {
	SessionUpdate string             `json:"sessionUpdate,omitzero"`
	ToolCallID    string             `json:"toolCallId"`
	Kind          string             `json:"kind,omitzero"`
	Status        string             `json:"status,omitzero"`
	Title         *string            `json:"title,omitzero"`
	Name          *string            `json:"name,omitzero"`
	Content       []ToolCallContent  `json:"content,omitzero"`
	Locations     []ToolCallLocation `json:"locations,omitzero"`
	RawInput      any                `json:"rawInput,omitzero"`
	RawOutput     any                `json:"rawOutput,omitzero"`
}

// UsageUpdate reports context window usage (`sessionUpdate: "usage_update"`).
type UsageUpdate struct {
	SessionUpdate string `json:"sessionUpdate"`
	Used          uint64 `json:"used"`
	Size          uint64 `json:"size"`
}

// PlanEntry represents one step in an ACP `plan` notification.
type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

// PlanUpdate emits the current DAG checklist (`sessionUpdate: "plan"`).
type PlanUpdate struct {
	SessionUpdate string      `json:"sessionUpdate"`
	Entries       []PlanEntry `json:"entries"`
}

// SessionInfoUpdate updates session metadata (`sessionUpdate: "session_info_update"`).
type SessionInfoUpdate struct {
	SessionUpdate string  `json:"sessionUpdate"`
	Title         *string `json:"title,omitzero"`
	UpdatedAt     *string `json:"updatedAt,omitzero"`
}

// AvailableCommandInput describes optional input hints for a slash command.
type AvailableCommandInput struct {
	Hint string `json:"hint"`
}

// AvailableCommand describes one slash command offered by the agent.
type AvailableCommand struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Input       *AvailableCommandInput `json:"input,omitzero"`
}

// AvailableCommandsUpdate advertises supported slash commands (`sessionUpdate: "available_commands_update"`).
type AvailableCommandsUpdate struct {
	SessionUpdate     string             `json:"sessionUpdate"`
	AvailableCommands []AvailableCommand `json:"availableCommands"`
}

// ContentBlock represents an ACP content block.
type ContentBlock struct {
	Type     string                    `json:"type"`
	Text     string                    `json:"text,omitzero"`
	Data     string                    `json:"data,omitzero"`
	MimeType string                    `json:"mimeType,omitzero"`
	URI      string                    `json:"uri,omitzero"`
	Name     string                    `json:"name,omitzero"`
	Title    *string                   `json:"title,omitzero"`
	Resource *EmbeddedResourceContents `json:"resource,omitzero"`
}

// EmbeddedResourceContents represents text or binary resource data inside a `resource` block.
type EmbeddedResourceContents struct {
	URI      string  `json:"uri"`
	MimeType *string `json:"mimeType,omitzero"`
	Text     *string `json:"text,omitzero"`
	Blob     *string `json:"blob,omitzero"`
}

// PermissionOption describes one user decision option in session/request_permission.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// RequestPermissionRequest asks the client to authorize a tool call.
type RequestPermissionRequest struct {
	SessionID string              `json:"sessionId"`
	ToolCall  ToolCallPatchUpdate `json:"toolCall"`
	Options   []PermissionOption  `json:"options"`
}

// RequestPermissionOutcome is the outcome field in RequestPermissionResponse.
type RequestPermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitzero"`
}

// RequestPermissionResponse is the client's decision on a permission request.
type RequestPermissionResponse struct {
	Outcome RequestPermissionOutcome `json:"outcome"`
}
