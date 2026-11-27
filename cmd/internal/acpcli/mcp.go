package acpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

const (
	mcpProtocolVersion  = "2025-03-26"
	mcpRemotePlanType   = operation.RemoteJobPlanType("mcp")
	mcpRemotePlanVer    = operation.RemoteJobPlanVersion(1)
	maxToolNameLength   = 64
	mcpConnectTimeout   = 15 * time.Second
	mcpCallWaitFallback = 5 * time.Minute
)

type mcpEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type mcpHTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type mcpServerSpec struct {
	Type    string          `json:"type"`
	Name    string          `json:"name"`
	Command string          `json:"command"`
	Args    []string        `json:"args"`
	Env     []mcpEnvVar     `json:"env"`
	URL     string          `json:"url"`
	Headers []mcpHTTPHeader `json:"headers"`
}

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpCallContent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	URI      string `json:"uri"`
	Resource *struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Text     string `json:"text"`
	} `json:"resource"`
}

type mcpCallResult struct {
	Content []mcpCallContent `json:"content"`
	IsError bool             `json:"isError"`
}

type mcpClient interface {
	Call(ctx context.Context, method string, params any, dst any) error
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

type mcpToolBinding struct {
	llmName    string
	serverName string
	remoteName string
	client     mcpClient
	definition llm.Tool
}

// mcpSessionManager owns live MCP server connections and bridges their tools
// into unreal-agent's tool.Registry and operation.RemoteJobHandler.
type mcpSessionManager struct {
	mu      sync.RWMutex
	clients []mcpClient
	order   []string
	byName  map[string]mcpToolBinding
}

func newMCPSessionManager() *mcpSessionManager {
	return &mcpSessionManager{
		byName: make(map[string]mcpToolBinding),
	}
}

func (m *mcpSessionManager) Sync(ctx context.Context, cwd string, rawServers []jsontext.Value, stderr io.Writer) error {
	specs, err := parseMCPServerSpecs(rawServers)
	if err != nil {
		return err
	}
	if len(specs) == 0 {
		return nil
	}

	next := newMCPSessionManager()
	usedNames := make(map[string]int)

	for _, spec := range specs {
		connCtx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
		client, err := connectMCPServer(connCtx, cwd, spec, stderr)
		cancel()
		if err != nil {
			if stderr != nil {
				_, _ = fmt.Fprintf(stderr, "unreal-agent-runner acp: mcp server %q unavailable: %v\n", spec.Name, err)
			}
			continue
		}

		initCtx, initCancel := context.WithTimeout(ctx, mcpConnectTimeout)
		tools, err := initializeAndListMCPTools(initCtx, client)
		initCancel()
		if err != nil {
			_ = client.Close()
			if stderr != nil {
				_, _ = fmt.Fprintf(stderr, "unreal-agent-runner acp: mcp server %q handshake failed: %v\n", spec.Name, err)
			}
			continue
		}

		next.clients = append(next.clients, client)
		for _, t := range tools {
			if strings.TrimSpace(t.Name) == "" {
				continue
			}
			llmName := uniqueMCPToolName(spec.Name, t.Name, usedNames)
			params := t.InputSchema
			if len(params) == 0 {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			desc := strings.TrimSpace(t.Description)
			if desc == "" {
				desc = fmt.Sprintf("MCP tool %s from server %s.", t.Name, spec.Name)
			} else {
				desc = fmt.Sprintf("[MCP:%s] %s", spec.Name, desc)
			}
			next.order = append(next.order, llmName)
			next.byName[llmName] = mcpToolBinding{
				llmName:    llmName,
				serverName: spec.Name,
				remoteName: t.Name,
				client:     client,
				definition: llm.Tool{
					Type:        llm.ToolFunction,
					Name:        llmName,
					Description: desc,
					Parameters:  params,
				},
			}
		}
	}

	m.mu.Lock()
	oldClients := m.clients
	m.clients = next.clients
	m.order = next.order
	m.byName = next.byName
	m.mu.Unlock()

	for _, old := range oldClients {
		_ = old.Close()
	}
	return nil
}

func (m *mcpSessionManager) Close() error {
	m.mu.Lock()
	clients := m.clients
	m.clients = nil
	m.order = nil
	m.byName = make(map[string]mcpToolBinding)
	m.mu.Unlock()

	var closeErr error
	for _, c := range clients {
		if err := c.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	return closeErr
}

func (m *mcpSessionManager) ToolCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.order)
}

func (m *mcpSessionManager) ServerCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.clients)
}

func (m *mcpSessionManager) Lookup(llmName string) (mcpToolBinding, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	binding, ok := m.byName[llmName]
	return binding, ok
}

func (m *mcpSessionManager) Definitions() []tool.Definition {
	m.mu.RLock()
	defer m.mu.RUnlock()
	defs := make([]tool.Definition, 0, len(m.order))
	for _, name := range m.order {
		defs = append(defs, tool.Definition{Tool: m.byName[name].definition})
	}
	return defs
}

func (m *mcpSessionManager) WrapRegistry(base tool.Registry) tool.Registry {
	if m.ToolCount() == 0 {
		return base
	}
	return &mcpWrappedRegistry{
		base:       base,
		manager:    m,
		translator: &mcpToolTranslator{manager: m},
	}
}

func (m *mcpSessionManager) NewRemoteJobHandler(ctx context.Context) *mcpRemoteJobHandler {
	return &mcpRemoteJobHandler{
		ctx:     ctx,
		manager: m,
		updates: make(chan operation.Operation, 32),
		cancels: make(map[operation.ID]context.CancelFunc),
	}
}

type mcpWrappedRegistry struct {
	base       tool.Registry
	manager    *mcpSessionManager
	translator tool.Translator
}

func (w *mcpWrappedRegistry) StaticDefinitions() []tool.Definition {
	defs := w.base.StaticDefinitions()
	return append(defs, w.manager.Definitions()...)
}

func (w *mcpWrappedRegistry) Resolve(name string) (tool.Translator, bool) {
	if _, ok := w.manager.Lookup(name); ok {
		return w.translator, true
	}
	return w.base.Resolve(name)
}

func (w *mcpWrappedRegistry) RegisterSkill(skill tool.Skill) (tool.RegistrationID, error) {
	return w.base.RegisterSkill(skill)
}

func (w *mcpWrappedRegistry) UnregisterSkill(id tool.RegistrationID) {
	w.base.UnregisterSkill(id)
}

func (w *mcpWrappedRegistry) Skills() []tool.Skill {
	return w.base.Skills()
}

type mcpJobPlanData struct {
	ToolName  string         `json:"tool_name"`
	Arguments map[string]any `json:"arguments,omitzero"`
}

type mcpToolTranslator struct {
	manager *mcpSessionManager
}

func (t *mcpToolTranslator) Translate(ctx tool.Context, call llm.ToolCall) tool.CallStatus {
	if _, ok := t.manager.Lookup(call.Name); !ok {
		return tool.CallStatus{Error: fmt.Sprintf("MCP tool %q is not registered", call.Name)}
	}
	args := map[string]any{}
	if strings.TrimSpace(call.Arguments) != "" {
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
			return tool.CallStatus{Error: fmt.Sprintf("decode %s arguments: %v", call.Name, err)}
		}
	}
	data, err := json.Marshal(mcpJobPlanData{
		ToolName:  call.Name,
		Arguments: args,
	})
	if err != nil {
		return tool.CallStatus{Error: fmt.Sprintf("encode %s plan: %v", call.Name, err)}
	}
	spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{
		Type:    mcpRemotePlanType,
		Version: mcpRemotePlanVer,
		Data:    data,
	})
	if err != nil {
		return tool.CallStatus{Error: fmt.Sprintf("build %s operation: %v", call.Name, err)}
	}
	return tool.CallStatus{WaitingFor: []operation.ID{ctx.Submit(spec)}}
}

func (t *mcpToolTranslator) TranslateResult(callID string, status tool.CallStatus, ops []operation.Operation) (tool.Result, error) {
	if status.Error != "" {
		return mcpToolResult{CallID: callID, Error: status.Error}, nil
	}
	if len(ops) == 0 {
		return mcpToolResult{CallID: callID, Error: "MCP operation missing"}, nil
	}
	op := ops[0]
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return mcpToolResult{CallID: callID, Error: err.Error()}, nil
	}
	if op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled || state.TerminalError != "" {
		errMsg := state.TerminalError
		if errMsg == "" {
			errMsg = fmt.Sprintf("MCP tool operation %s", op.Status)
		}
		return mcpToolResult{CallID: callID, Output: state.TerminalResult, Error: errMsg}, nil
	}
	return mcpToolResult{CallID: callID, Output: state.TerminalResult}, nil
}

type mcpToolResult struct {
	CallID string
	Output string
	Error  string
}

func (r mcpToolResult) ToLLMResult() llm.ToolResult {
	text := r.Output
	if r.Error != "" {
		if text != "" {
			text += "\n\nError: " + r.Error
		} else {
			text = "Error: " + r.Error
		}
	}
	if text == "" {
		text = "(no output)"
	}
	return llm.ToolResult{
		CallID: r.CallID,
		Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}},
	}
}

type mcpRemoteJobHandler struct {
	ctx     context.Context
	manager *mcpSessionManager
	updates chan operation.Operation

	mu      sync.Mutex
	cancels map[operation.ID]context.CancelFunc
	wg      sync.WaitGroup
}

var _ operation.RemoteJobHandler = (*mcpRemoteJobHandler)(nil)

func (h *mcpRemoteJobHandler) RemoteJobPlanType() operation.RemoteJobPlanType {
	return mcpRemotePlanType
}
func (h *mcpRemoteJobHandler) RemoteJobPlanVersion() operation.RemoteJobPlanVersion {
	return mcpRemotePlanVer
}
func (h *mcpRemoteJobHandler) RemoteJobUpdates() <-chan operation.Operation { return h.updates }

func (h *mcpRemoteJobHandler) AddRemoteJob(op operation.Operation) error {
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return err
	}
	var plan mcpJobPlanData
	if err := json.Unmarshal(state.Plan.Data, &plan); err != nil {
		return err
	}

	opCtx, opCancel := context.WithTimeout(h.ctx, mcpCallWaitFallback)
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

		nextState := state
		status := operation.StatusCompleted

		binding, ok := h.manager.Lookup(plan.ToolName)
		if !ok {
			status = operation.StatusFailed
			nextState.TerminalError = fmt.Sprintf("MCP tool %q is not connected", plan.ToolName)
		} else {
			var res mcpCallResult
			callErr := binding.client.Call(opCtx, "tools/call", map[string]any{
				"name":      binding.remoteName,
				"arguments": plan.Arguments,
			}, &res)
			if callErr != nil {
				if h.ctx.Err() != nil || errors.Is(callErr, context.Canceled) {
					status = operation.StatusCanceled
				} else {
					status = operation.StatusFailed
				}
				nextState.TerminalError = callErr.Error()
			} else {
				text := formatMCPCallContent(res.Content)
				nextState.TerminalResult = text
				if res.IsError {
					status = operation.StatusFailed
					if text != "" {
						nextState.TerminalError = text
					} else {
						nextState.TerminalError = fmt.Sprintf("MCP tool %s reported an error", binding.remoteName)
					}
				}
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

func (h *mcpRemoteJobHandler) CancelRemoteJob(id operation.ID, _ string) error {
	h.mu.Lock()
	cancel := h.cancels[id]
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func formatMCPCallContent(blocks []mcpCallContent) string {
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		case "image":
			parts = append(parts, fmt.Sprintf("[MCP image: %s (%d base64 chars)]", b.MimeType, len(b.Data)))
		case "resource":
			if b.Resource != nil {
				if b.Resource.Text != "" {
					parts = append(parts, fmt.Sprintf("--- %s ---\n%s", b.Resource.URI, b.Resource.Text))
				} else if b.Resource.URI != "" {
					parts = append(parts, fmt.Sprintf("[MCP resource: %s]", b.Resource.URI))
				}
			}
		default:
			if b.Text != "" {
				parts = append(parts, b.Text)
			} else if b.URI != "" {
				parts = append(parts, fmt.Sprintf("[MCP %s: %s]", b.Type, b.URI))
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

func parseMCPServerSpecs(raw []jsontext.Value) ([]mcpServerSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	specs := make([]mcpServerSpec, 0, len(raw))
	for i, item := range raw {
		if len(bytes.TrimSpace(item)) == 0 || bytes.Equal(bytes.TrimSpace(item), []byte("null")) {
			continue
		}
		var spec mcpServerSpec
		if err := json.Unmarshal(item, &spec); err != nil {
			return nil, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode mcpServers[%d]: %v", i, err))
		}
		if strings.TrimSpace(spec.Name) == "" {
			return nil, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("mcpServers[%d].name must be set", i))
		}
		switch spec.Type {
		case "", "stdio":
			if strings.TrimSpace(spec.Command) == "" {
				return nil, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("mcpServers[%d].command must be set", i))
			}
		case "http":
			if strings.TrimSpace(spec.URL) == "" {
				return nil, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("mcpServers[%d].url must be set", i))
			}
		case "sse":
			// Advertised sse: false in capabilities; reject cleanly at runtime if sent.
			return nil, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("mcpServers[%d]: SSE MCP transport is not supported (use stdio or http)", i))
		default:
			return nil, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("mcpServers[%d]: unsupported MCP transport %q", i, spec.Type))
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

func connectMCPServer(ctx context.Context, cwd string, spec mcpServerSpec, stderr io.Writer) (mcpClient, error) {
	switch spec.Type {
	case "", "stdio":
		return newStdioMCPClient(cwd, spec, stderr)
	case "http":
		return newHTTPMCPClient(spec), nil
	default:
		return nil, fmt.Errorf("unsupported MCP transport %q", spec.Type)
	}
}

func initializeAndListMCPTools(ctx context.Context, client mcpClient) ([]mcpToolDef, error) {
	var initResult jsontext.Value
	if err := client.Call(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "unreal-agent",
			"version": "1.0.0",
		},
	}, &initResult); err != nil {
		return nil, err
	}
	_ = client.Notify(ctx, "notifications/initialized", map[string]any{})

	var all []mcpToolDef
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Tools      []mcpToolDef `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := client.Call(ctx, "tools/list", params, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	return all, nil
}

func sanitizeToolIdent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "tool"
	}
	return out
}

func uniqueMCPToolName(serverName, toolName string, used map[string]int) string {
	base := "mcp__" + sanitizeToolIdent(serverName) + "__" + sanitizeToolIdent(toolName)
	if len(base) > maxToolNameLength {
		base = base[:maxToolNameLength]
	}
	count := used[base]
	used[base] = count + 1
	if count == 0 {
		return base
	}
	suffix := "_" + strconv.Itoa(count+1)
	prefixLen := min(len(base), maxToolNameLength-len(suffix))
	return base[:prefixLen] + suffix
}

type mcpRPCMessage struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  string         `json:"method,omitzero"`
	Params  any            `json:"params,omitzero"`
	Result  jsontext.Value `json:"result,omitzero"`
	Error   *RPCError      `json:"error,omitzero"`
}

type stdioMCPClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	cancel context.CancelFunc

	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[string]chan mcpRPCMessage
	nextID    atomic.Int64
	closed    chan struct{}
	waitDone  chan error
}

func newStdioMCPClient(cwd string, spec mcpServerSpec, stderr io.Writer) (*stdioMCPClient, error) {
	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, spec.Command, spec.Args...)
	cmd.Dir = cwd
	env := os.Environ()
	for _, e := range spec.Env {
		env = append(env, e.Name+"="+e.Value)
	}
	cmd.Env = env
	if stderr != nil {
		cmd.Stderr = stderr
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("open mcp stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("open mcp stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start mcp command %q: %w", spec.Command, err)
	}

	client := &stdioMCPClient{
		cmd:      cmd,
		stdin:    stdin,
		cancel:   cancel,
		pending:  make(map[string]chan mcpRPCMessage),
		closed:   make(chan struct{}),
		waitDone: make(chan error, 1),
	}
	go client.readLoop(stdout)
	return client, nil
}

func (c *stdioMCPClient) readLoop(stdout io.Reader) {
	defer func() {
		close(c.closed)
		c.waitDone <- c.cmd.Wait()
	}()
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var msg mcpRPCMessage
			if json.Unmarshal(trimmed, &msg) == nil {
				hasID, key, valid := canonicalIDKey(msg.ID)
				if hasID && valid && msg.Method == "" {
					c.pendingMu.Lock()
					ch := c.pending[key]
					if ch != nil {
						delete(c.pending, key)
					}
					c.pendingMu.Unlock()
					if ch != nil {
						ch <- msg
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *stdioMCPClient) Call(ctx context.Context, method string, params any, dst any) error {
	id := c.nextID.Add(1)
	idRaw := jsontext.Value(strconv.FormatInt(id, 10))
	_, key, _ := canonicalIDKey(idRaw)
	ch := make(chan mcpRPCMessage, 1)

	c.pendingMu.Lock()
	c.pending[key] = ch
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
	}()

	req := mcpRPCMessage{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  params,
	}
	if err := c.writeMessage(req); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return errors.New("mcp server closed stdout")
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if dst != nil && len(bytes.TrimSpace(resp.Result)) > 0 {
			return json.Unmarshal(resp.Result, dst)
		}
		return nil
	}
}

func (c *stdioMCPClient) Notify(_ context.Context, method string, params any) error {
	return c.writeMessage(mcpRPCMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (c *stdioMCPClient) writeMessage(msg mcpRPCMessage) error {
	encoded, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(append(encoded, '\n'))
	return err
}

func (c *stdioMCPClient) Close() error {
	c.writeMu.Lock()
	_ = c.stdin.Close()
	c.writeMu.Unlock()
	c.cancel()
	select {
	case <-c.waitDone:
	case <-time.After(2 * time.Second):
	}
	return nil
}

type httpMCPClient struct {
	url        string
	headers    []mcpHTTPHeader
	httpClient *http.Client
	nextID     atomic.Int64

	mu        sync.Mutex
	sessionID string
}

func newHTTPMCPClient(spec mcpServerSpec) *httpMCPClient {
	return &httpMCPClient{
		url:        spec.URL,
		headers:    spec.Headers,
		httpClient: &http.Client{},
	}
}

func (c *httpMCPClient) Call(ctx context.Context, method string, params any, dst any) error {
	id := c.nextID.Add(1)
	idRaw := jsontext.Value(strconv.FormatInt(id, 10))
	payload := mcpRPCMessage{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  params,
	}
	respMsg, err := c.post(ctx, payload, true)
	if err != nil {
		return err
	}
	if respMsg.Error != nil {
		return respMsg.Error
	}
	if dst != nil && len(bytes.TrimSpace(respMsg.Result)) > 0 {
		return json.Unmarshal(respMsg.Result, dst)
	}
	return nil
}

func (c *httpMCPClient) Notify(ctx context.Context, method string, params any) error {
	_, err := c.post(ctx, mcpRPCMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}, false)
	return err
}

func (c *httpMCPClient) Close() error {
	c.httpClient.CloseIdleConnections()
	return nil
}

func (c *httpMCPClient) post(ctx context.Context, msg mcpRPCMessage, expectReply bool) (mcpRPCMessage, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return mcpRPCMessage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return mcpRPCMessage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for _, h := range c.headers {
		req.Header.Set(h.Name, h.Value)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return mcpRPCMessage{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if nextSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); nextSID != "" {
		c.mu.Lock()
		c.sessionID = nextSID
		c.mu.Unlock()
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return mcpRPCMessage{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mcpRPCMessage{}, fmt.Errorf("mcp HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if !expectReply || len(bytes.TrimSpace(raw)) == 0 {
		return mcpRPCMessage{}, nil
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		return parseSSERPCResponse(raw, msg.ID)
	}

	var decoded mcpRPCMessage
	if err := json.Unmarshal(bytes.TrimSpace(raw), &decoded); err != nil {
		return mcpRPCMessage{}, fmt.Errorf("decode mcp HTTP JSON response: %w", err)
	}
	return decoded, nil
}

func parseSSERPCResponse(raw []byte, wantID jsontext.Value) (mcpRPCMessage, error) {
	_, wantKey, _ := canonicalIDKey(wantID)
	var dataBuf bytes.Buffer
	var firstMsg *mcpRPCMessage

	flushFrame := func() (mcpRPCMessage, bool) {
		if dataBuf.Len() == 0 {
			return mcpRPCMessage{}, false
		}
		payload := bytes.TrimSpace(dataBuf.Bytes())
		dataBuf.Reset()
		if len(payload) == 0 {
			return mcpRPCMessage{}, false
		}
		var msg mcpRPCMessage
		if json.Unmarshal(payload, &msg) != nil {
			return mcpRPCMessage{}, false
		}
		if firstMsg == nil && msg.Method == "" {
			copyMsg := msg
			firstMsg = &copyMsg
		}
		hasID, key, valid := canonicalIDKey(msg.ID)
		if hasID && valid && key == wantKey && msg.Method == "" {
			return msg, true
		}
		return mcpRPCMessage{}, false
	}

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if msg, ok := flushFrame(); ok {
				return msg, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			part := strings.TrimPrefix(line, "data:")
			part = strings.TrimPrefix(part, " ")
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(part)
		}
	}
	if msg, ok := flushFrame(); ok {
		return msg, nil
	}
	if firstMsg != nil {
		return *firstMsg, nil
	}
	return mcpRPCMessage{}, errors.New("mcp SSE response contained no JSON-RPC message")
}
