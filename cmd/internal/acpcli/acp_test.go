package acpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/providers"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

type fakeLLMClient struct {
	mu      sync.Mutex
	respond func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error)
	calls   int
	reqs    []llm.Request
	closed  atomic.Bool
}

func (f *fakeLLMClient) Respond(ctx context.Context, req llm.Request, opts llm.RequestOptions) (llm.Response, error) {
	f.mu.Lock()
	f.calls++
	f.reqs = append(f.reqs, req)
	fn := f.respond
	f.mu.Unlock()
	if fn == nil {
		return llm.Response{Stop: llm.StopComplete}, nil
	}
	return fn(ctx, req, opts)
}

func (f *fakeLLMClient) Close() error {
	f.closed.Store(true)
	return nil
}

type testClientHarness struct {
	t        *testing.T
	clientIn *io.PipeWriter
	outRead  *bufio.Reader
	stderr   bytes.Buffer
	done     chan error
	nextID   atomic.Int64

	mu      sync.Mutex
	onReq   func(method string, id jsontext.Value, params jsontext.Value) (any, *RPCError)
	updates []SessionNotification
	waiters map[string]chan rpcEnvelope
}

func startTestServer(t *testing.T, opts Options) *testClientHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &testClientHarness{
		t:        t,
		clientIn: inW,
		outRead:  bufio.NewReaderSize(outR, 1024*1024),
		done:     make(chan error, 1),
		waiters:  make(map[string]chan rpcEnvelope),
	}
	go func() {
		err := Serve(t.Context(), inR, outW, &h.stderr, opts)
		_ = outW.Close()
		h.done <- err
	}()
	go h.readLoop(outR)

	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("acp server did not stop within timeout")
		}
	})
	return h
}

func (h *testClientHarness) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 1024*1024)
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var env rpcEnvelope
			if uErr := json.Unmarshal(trimmed, &env); uErr != nil {
				continue
			}
			hasID, idKey, validID := canonicalIDKey(env.ID)
			if env.Method != "" && !hasID {
				// Notification from server.
				if env.Method == "session/update" {
					var note SessionNotification
					if json.Unmarshal(env.Params, &note) == nil {
						h.mu.Lock()
						h.updates = append(h.updates, note)
						h.mu.Unlock()
					}
				}
			} else if env.Method != "" && hasID && validID {
				// Server->client request (e.g. session/request_permission).
				h.mu.Lock()
				cb := h.onReq
				h.mu.Unlock()
				var result any = struct{}{}
				var rpcErr *RPCError
				if cb != nil {
					result, rpcErr = cb(env.Method, env.ID, env.Params)
				}
				resp := rpcOutboundResponse{
					JSONRPC: "2.0",
					ID:      env.ID,
				}
				if rpcErr != nil {
					resp.Error = rpcErr
				} else {
					resp.Result = result
				}
				if encoded, mErr := json.Marshal(resp); mErr == nil {
					_, _ = h.clientIn.Write(append(encoded, '\n'))
				}
			} else if env.Method == "" && hasID && validID {
				h.mu.Lock()
				ch := h.waiters[idKey]
				if ch != nil {
					delete(h.waiters, idKey)
				}
				h.mu.Unlock()
				if ch != nil {
					ch <- env
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (h *testClientHarness) callRaw(method string, params any) rpcEnvelope {
	h.t.Helper()
	id := h.nextID.Add(1)
	idRaw := jsontext.Value(fmt.Sprintf("%d", id))
	_, idKey, _ := canonicalIDKey(idRaw)
	ch := make(chan rpcEnvelope, 1)
	h.mu.Lock()
	h.waiters[idKey] = ch
	h.mu.Unlock()

	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	encoded, err := json.Marshal(msg)
	if err != nil {
		h.t.Fatalf("marshal %s: %v", method, err)
	}
	if _, err := h.clientIn.Write(append(encoded, '\n')); err != nil {
		h.t.Fatalf("write %s: %v", method, err)
	}
	select {
	case env := <-ch:
		return env
	case <-time.After(15 * time.Second):
		h.t.Fatalf("timeout waiting for %s response", method)
		return rpcEnvelope{}
	}
}

func (h *testClientHarness) call(method string, params, dst any) {
	h.t.Helper()
	env := h.callRaw(method, params)
	if env.Error != nil {
		h.t.Fatalf("%s returned error (%d): %s", method, env.Error.Code, env.Error.Message)
	}
	if dst != nil && len(bytes.TrimSpace(env.Result)) > 0 {
		if err := json.Unmarshal(env.Result, dst); err != nil {
			h.t.Fatalf("decode %s result: %v\nraw=%s", method, err, string(env.Result))
		}
	}
}

func (h *testClientHarness) notify(method string, params any) {
	h.t.Helper()
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	encoded, err := json.Marshal(msg)
	if err != nil {
		h.t.Fatalf("marshal %s: %v", method, err)
	}
	if _, err := h.clientIn.Write(append(encoded, '\n')); err != nil {
		h.t.Fatalf("write %s: %v", method, err)
	}
}

func (h *testClientHarness) takeUpdates() []SessionNotification {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := slices.Clone(h.updates)
	h.updates = nil
	return out
}

func testProvidersWithFake(fake *fakeLLMClient) []providers.Provider {
	return []providers.Provider{
		{
			Name:              "openai",
			BaseURL:           "https://example.invalid/openai",
			DefaultModel:      "gpt-6-astra",
			APIKeyEnvironment: "OPENAI_API_KEY",
			NewClient: func(_, _ string, _ int, _ func(string) string) (providers.Client, error) {
				return fake, nil
			},
		},
		{
			Name:              "home-llama",
			BaseURL:           "https://example.invalid/llama",
			DefaultModel:      "qwen3.8-pi-cuda",
			APIKeyEnvironment: "HOME_VLLM_API_KEY",
			NewClient: func(_, _ string, _ int, _ func(string) string) (providers.Client, error) {
				return fake, nil
			},
		},
		{
			Name:              "openrouter",
			BaseURL:           "https://example.invalid/openrouter",
			APIKeyEnvironment: "OPENROUTER_API_KEY",
			NewClient: func(_, _ string, _ int, _ func(string) string) (providers.Client, error) {
				return fake, nil
			},
		},
	}
}

func testEnv(env map[string]string) func(string) string {
	return func(key string) string {
		return env[key]
	}
}

func decodeUpdateType(t *testing.T, update any) (string, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("marshal update: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal update: %v", err)
	}
	kind, _ := m["sessionUpdate"].(string)
	return kind, m
}

func TestACPInitializeAuthenticateAndErrors(t *testing.T) {
	sessionDir, configDir := t.TempDir(), t.TempDir()
	fake := &fakeLLMClient{}
	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
		}),
		Version: "1.2.3",
	})

	var initResp InitializeResponse
	h.call("initialize", InitializeRequest{ProtocolVersion: 1}, &initResp)
	if initResp.ProtocolVersion != 1 {
		t.Fatalf("protocolVersion = %d, want 1", initResp.ProtocolVersion)
	}
	if !initResp.AgentCapabilities.LoadSession ||
		!initResp.AgentCapabilities.PromptCapabilities.Image ||
		!initResp.AgentCapabilities.PromptCapabilities.EmbeddedContext ||
		!initResp.AgentCapabilities.McpCapabilities.HTTP {
		t.Fatalf("unexpected capabilities: %+v", initResp.AgentCapabilities)
	}
	if initResp.AgentCapabilities.SessionCapabilities.List == nil ||
		initResp.AgentCapabilities.SessionCapabilities.Delete == nil ||
		initResp.AgentCapabilities.SessionCapabilities.Resume == nil ||
		initResp.AgentCapabilities.SessionCapabilities.Fork == nil ||
		initResp.AgentCapabilities.SessionCapabilities.Close == nil {
		t.Fatalf("missing session capabilities: %+v", initResp.AgentCapabilities.SessionCapabilities)
	}
	if initResp.AgentInfo == nil || initResp.AgentInfo.Name != "unreal-agent-runner" || initResp.AgentInfo.Version != "1.2.3" {
		t.Fatalf("unexpected agentInfo: %+v", initResp.AgentInfo)
	}
	if initResp.AuthMethods == nil || len(initResp.AuthMethods) != 0 {
		t.Fatalf("authMethods = %#v, want non-nil empty slice", initResp.AuthMethods)
	}

	var authResp AuthenticateResponse
	h.call("authenticate", AuthenticateRequest{MethodID: "default"}, &authResp)

	unknown := h.callRaw("nonexistent/method", map[string]any{})
	if unknown.Error == nil || unknown.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("unknown method error = %+v, want %d", unknown.Error, ErrCodeMethodNotFound)
	}

	// Send invalid JSON directly and verify ParseError (-32700) does not kill the server.
	if _, err := io.WriteString(h.clientIn, "{broken json\n"); err != nil {
		t.Fatal(err)
	}
	var initAgain InitializeResponse
	h.call("initialize", InitializeRequest{ProtocolVersion: 1}, &initAgain)
	if initAgain.ProtocolVersion != 1 {
		t.Fatalf("server stopped responding after parse error")
	}
}

func TestACPConfigOptionsMultiProviderAndPinned(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()
	fake := &fakeLLMClient{}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME":   configDir,
			"OPENAI_API_KEY":    "sk-test",
			"HOME_VLLM_API_KEY": "llama-test",
		}),
	})

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)
	if created.SessionID == "" {
		t.Fatal("missing sessionId")
	}
	if created.Models == nil || !strings.HasPrefix(created.Models.CurrentModelID, "openai/") {
		t.Fatalf("models = %+v", created.Models)
	}
	if created.Modes == nil || created.Modes.CurrentModeID != "full" {
		t.Fatalf("modes = %+v", created.Modes)
	}

	findOpt := func(opts []SessionConfigOption, id string) (SessionConfigOption, bool) {
		for _, o := range opts {
			if o.ID == id {
				return o, true
			}
		}
		return SessionConfigOption{}, false
	}

	if _, ok := findOpt(created.ConfigOptions, configIDThoughtLevel); !ok {
		t.Fatalf("expected thought_level for openai model")
	}

	// Switch to home-llama -> thought_level must disappear.
	var updated SetSessionConfigOptionResponse
	h.call("session/set_config_option", map[string]any{
		"sessionId": created.SessionID,
		"configId":  "model",
		"value":     "home-llama/qwen3.8-pi-cuda",
	}, &updated)
	if modelOpt, ok := findOpt(updated.ConfigOptions, configIDModel); !ok || modelOpt.CurrentValue != "home-llama/qwen3.8-pi-cuda" {
		t.Fatalf("model configOption after switch = %+v", modelOpt)
	}
	if _, ok := findOpt(updated.ConfigOptions, configIDThoughtLevel); ok {
		t.Fatalf("home-llama must omit thought_level from configOptions")
	}

	// Setting thought_level while on home-llama returns invalid params.
	errEnv := h.callRaw("session/set_config_option", map[string]any{
		"sessionId": created.SessionID,
		"configId":  "thought_level",
		"value":     "low",
	})
	if errEnv.Error == nil || errEnv.Error.Code != ErrCodeInvalidParams {
		t.Fatalf("thought_level on home-llama error = %+v, want %d", errEnv.Error, ErrCodeInvalidParams)
	}

	// Switch back to openai via legacy session/set_model and confirm thought_level returns.
	var setModelResp SetSessionModelResponse
	h.call("session/set_model", SetSessionModelRequest{
		SessionID: created.SessionID,
		ModelID:   "openai/gpt-6-luna",
	}, &setModelResp)
	h.call("session/set_config_option", map[string]any{
		"sessionId": created.SessionID,
		"configId":  "thought_level",
		"value":     "xhigh",
	}, &updated)
	if tl, ok := findOpt(updated.ConfigOptions, configIDThoughtLevel); !ok || tl.CurrentValue != "xhigh" {
		t.Fatalf("thought_level after switch = %+v", tl)
	}

	// Invalid mode fails cleanly.
	badMode := h.callRaw("session/set_config_option", map[string]any{
		"sessionId": created.SessionID,
		"configId":  "mode",
		"value":     "bogus",
	})
	if badMode.Error == nil || badMode.Error.Code != ErrCodeInvalidParams {
		t.Fatalf("invalid mode error = %+v", badMode.Error)
	}

	// Verify pinned provider mode uses bare model IDs (including slash-containing OpenRouter models).
	hPinned := startTestServer(t, Options{
		Provider:         "openrouter",
		SessionDirectory: t.TempDir(),
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME":    configDir,
			"OPENROUTER_API_KEY": "or-test",
		}),
	})
	var pinnedSess NewSessionResponse
	hPinned.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &pinnedSess)
	if mOpt, ok := findOpt(pinnedSess.ConfigOptions, configIDModel); !ok || strings.HasPrefix(mOpt.CurrentValue, "openrouter/") {
		t.Fatalf("pinned mode should expose bare model ID, got %+v", mOpt)
	}
	var pinnedUpdated SetSessionConfigOptionResponse
	hPinned.call("session/set_config_option", map[string]any{
		"sessionId": pinnedSess.SessionID,
		"configId":  "model",
		"value":     "anthropic/claude-opus-5.5",
	}, &pinnedUpdated)
	if mOpt, ok := findOpt(pinnedUpdated.ConfigOptions, configIDModel); !ok || mOpt.CurrentValue != "anthropic/claude-opus-5.5" {
		t.Fatalf("pinned model after update = %+v", mOpt)
	}
}

func TestACPPromptReasoningToolCallAndFollowUp(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	var step atomic.Int64
	fake := &fakeLLMClient{
		respond: func(_ context.Context, req llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			n := step.Add(1)
			switch n {
			case 1:
				return llm.Response{
					ID:   "resp-1",
					Stop: llm.StopComplete,
					Output: []llm.Item{
						{
							Type: llm.ItemProvider,
							Data: llm.ProviderItem{
								Type:    "reasoning",
								Raw:     jsontext.Value(`{}`),
								Display: &llm.ProviderDisplay{Kind: llm.ProviderDisplayReasoning, Text: "Checking workspace first."},
							},
						},
						{
							Type: llm.ItemMessage,
							Data: llm.Message{Role: llm.RoleAssistant, Text: "Running echo command."},
						},
						{
							Type: llm.ItemToolCall,
							Data: llm.ToolCall{CallID: "call-1", Name: "Bash", Arguments: `{"command":"printf 'acp-ok'"}`},
						},
					},
					Usage: llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 100, OutputTokens: 20, ReasoningTokens: 5}},
				}, nil
			case 2:
				hasToolOut := false
				for _, item := range req.Input {
					if item.Type == llm.ItemToolResult {
						res := item.Data.(llm.ToolResult)
						if res.CallID == "call-1" && len(res.Output) > 0 && strings.Contains(res.Output[0].Value, "acp-ok") {
							hasToolOut = true
						}
					}
				}
				if !hasToolOut {
					return llm.Response{}, errors.New("missing Bash output in second turn")
				}
				return llm.Response{
					ID:   "resp-2",
					Stop: llm.StopComplete,
					Output: []llm.Item{
						{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Command returned acp-ok."}},
					},
					Usage: llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 150, OutputTokens: 10}},
				}, nil
			case 3:
				// Follow-up prompt must include previous assistant turn in Input.
				sawPrev := false
				for _, item := range req.Input {
					if item.Type == llm.ItemMessage {
						if msg := item.Data.(llm.Message); msg.Role == llm.RoleAssistant && strings.Contains(msg.Text, "Command returned acp-ok.") {
							sawPrev = true
						}
					}
				}
				if !sawPrev {
					return llm.Response{}, errors.New("follow-up turn lost conversation history")
				}
				return llm.Response{
					ID:   "resp-3",
					Stop: llm.StopComplete,
					Output: []llm.Item{
						{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Remembered turn 1."}},
					},
					Usage: llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 200, OutputTokens: 8}},
				}, nil
			default:
				return llm.Response{}, fmt.Errorf("unexpected turn %d", n)
			}
		},
	}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
			"SHELL":           "/bin/sh",
		}),
	})

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)

	var promptResp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "Run a test command"}},
	}, &promptResp)

	if promptResp.StopReason != StopReasonEndTurn {
		t.Fatalf("stopReason = %q, want end_turn", promptResp.StopReason)
	}
	if promptResp.Usage == nil || promptResp.Usage.InputTokens != 250 || promptResp.Usage.OutputTokens != 30 {
		t.Fatalf("usage = %+v", promptResp.Usage)
	}

	updates := h.takeUpdates()
	var kinds []string
	var sawThought, sawMsg1, sawToolStart, sawToolDone, sawFinalMsg bool
	for _, u := range updates {
		k, m := decodeUpdateType(t, u.Update)
		kinds = append(kinds, k)
		switch k {
		case "agent_thought_chunk":
			if content, _ := m["content"].(map[string]any); content["text"] == "Checking workspace first." {
				sawThought = true
			}
		case "agent_message_chunk":
			if content, _ := m["content"].(map[string]any); content["text"] == "Running echo command." {
				sawMsg1 = true
			} else if content["text"] == "Command returned acp-ok." {
				sawFinalMsg = true
			}
		case "tool_call":
			if m["kind"] == "execute" && m["status"] == "in_progress" {
				sawToolStart = true
			}
		case "tool_call_update":
			if m["status"] == "completed" {
				rawOut, _ := m["rawOutput"].(map[string]any)
				if rawOut["stdout"] == "acp-ok" {
					sawToolDone = true
				}
			}
		}
	}
	if !sawThought || !sawMsg1 || !sawToolStart || !sawToolDone || !sawFinalMsg {
		t.Fatalf("missing expected updates (kinds=%v, thought=%v, msg1=%v, start=%v, done=%v, final=%v)",
			kinds, sawThought, sawMsg1, sawToolStart, sawToolDone, sawFinalMsg)
	}

	// Second prompt on same session.
	var followResp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "What happened earlier?"}},
	}, &followResp)
	if followResp.StopReason != StopReasonEndTurn {
		t.Fatalf("follow-up stopReason = %q", followResp.StopReason)
	}
}

func TestACPCompactionIsNotStreamedAsAssistantMessage(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	// Configure tiny compaction threshold so turn 2 triggers TurnCompaction.
	cfgJSON := `{
  "providers": {
    "openai": {
      "info": {"id": "openai", "name": "OpenAI"},
      "models": [{"id": "gpt-6-astra", "name": "GPT-6 Astra", "context_window": 100000, "compaction_threshold": 50}]
    }
  }
}`
	unrealCfgDir := filepath.Join(configDir, "unreal-agent")
	if err := os.MkdirAll(unrealCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrealCfgDir, "settings.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int64
	fake := &fakeLLMClient{
		respond: func(_ context.Context, req llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			n := calls.Add(1)
			switch n {
			case 1:
				return llm.Response{
					ID:     "r1",
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Turn 1 reply."}}},
					Usage:  llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 25000, OutputTokens: 1000}},
				}, nil
			case 2:
				// Compaction request!
				return llm.Response{
					ID:     "r2",
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "INTERNAL_HANDOFF_SUMMARY"}}},
					Usage:  llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 500, OutputTokens: 50}},
				}, nil
			default:
				return llm.Response{
					ID:     "r3",
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Turn 2 reply."}}},
					Usage:  llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 600, OutputTokens: 20}},
				}, nil
			}
		},
	}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
		}),
	})

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)

	var p1 PromptResponse
	h.call("session/prompt", PromptRequest{SessionID: created.SessionID, Prompt: []ContentBlock{{Type: "text", Text: "first"}}}, &p1)
	h.takeUpdates()

	var p2 PromptResponse
	h.call("session/prompt", PromptRequest{SessionID: created.SessionID, Prompt: []ContentBlock{{Type: "text", Text: "second"}}}, &p2)
	if calls.Load() != 3 {
		t.Fatalf("expected compaction + turn 2 (3 calls), got %d", calls.Load())
	}
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		if kind == "agent_message_chunk" {
			content, _ := m["content"].(map[string]any)
			if text, _ := content["text"].(string); strings.Contains(text, "INTERNAL_HANDOFF_SUMMARY") {
				t.Fatalf("internal compaction summary leaked to agent_message_chunk")
			}
		}
	}
}

func TestACPCancelMidPrompt(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	started := make(chan struct{}, 1)
	var step atomic.Int64
	fake := &fakeLLMClient{
		respond: func(ctx context.Context, _ llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			if step.Add(1) == 1 {
				select {
				case started <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			}
			return llm.Response{
				Stop:   llm.StopComplete,
				Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Recovered after cancel."}}},
			}, nil
		},
	}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
		}),
	})

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)

	respCh := make(chan rpcEnvelope, 1)
	id := h.nextID.Add(1)
	_, idKey, _ := canonicalIDKey(jsontext.Value(fmt.Sprintf("%d", id)))
	h.mu.Lock()
	h.waiters[idKey] = respCh
	h.mu.Unlock()
	msg, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "session/prompt",
		"params": PromptRequest{
			SessionID: created.SessionID,
			Prompt:    []ContentBlock{{Type: "text", Text: "wait forever"}},
		},
	})
	if _, err := h.clientIn.Write(append(msg, '\n')); err != nil {
		t.Fatal(err)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("model call did not start")
	}

	h.notify("session/cancel", CancelNotification{SessionID: created.SessionID})

	select {
	case env := <-respCh:
		if env.Error != nil {
			t.Fatalf("cancelled prompt returned error: %+v", env.Error)
		}
		var pr PromptResponse
		if err := json.Unmarshal(env.Result, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.StopReason != StopReasonCancelled {
			t.Fatalf("stopReason = %q, want cancelled", pr.StopReason)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for cancelled prompt response")
	}

	// Subsequent prompt on the same session works cleanly.
	var next PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "continue"}},
	}, &next)
	if next.StopReason != StopReasonEndTurn {
		t.Fatalf("next stopReason = %q", next.StopReason)
	}
}

func TestACPLoadResumeListForkAndClose(t *testing.T) {
	workspace := t.TempDir()
	otherDir := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	fake := &fakeLLMClient{
		respond: func(_ context.Context, _ llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			return llm.Response{
				Stop:   llm.StopComplete,
				Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Hello from history."}}},
			}, nil
		},
	}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
		}),
	})

	var s1, s2 NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &s1)
	h.call("session/new", NewSessionRequest{Cwd: otherDir, McpServers: []jsontext.Value{}}, &s2)

	var pResp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: s1.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "Initial user prompt"}},
	}, &pResp)
	h.takeUpdates()

	// session/list filters by cwd.
	var listed ListSessionsResponse
	h.call("session/list", ListSessionsRequest{Cwd: &workspace}, &listed)
	if len(listed.Sessions) != 1 || listed.Sessions[0].SessionID != s1.SessionID {
		t.Fatalf("filtered list = %+v, want only %s", listed.Sessions, s1.SessionID)
	}

	// session/load replays history BEFORE returning LoadSessionResponse.
	var loaded LoadSessionResponse
	h.call("session/load", LoadSessionRequest{SessionID: s1.SessionID, Cwd: workspace, McpServers: []jsontext.Value{}}, &loaded)
	replayUpdates := h.takeUpdates()
	var sawUser, sawAgent bool
	for _, u := range replayUpdates {
		k, m := decodeUpdateType(t, u.Update)
		content, _ := m["content"].(map[string]any)
		if k == "user_message_chunk" && content["text"] == "Initial user prompt" {
			sawUser = true
		}
		if k == "agent_message_chunk" && content["text"] == "Hello from history." {
			sawAgent = true
		}
	}
	if !sawUser || !sawAgent {
		t.Fatalf("session/load replay missing chunks: user=%v agent=%v", sawUser, sawAgent)
	}

	// session/resume does NOT replay updates.
	var resumed ResumeSessionResponse
	h.call("session/resume", ResumeSessionRequest{SessionID: s1.SessionID, Cwd: workspace, McpServers: []jsontext.Value{}}, &resumed)
	if len(h.takeUpdates()) != 0 {
		t.Fatalf("session/resume unexpectedly replayed updates")
	}

	// session/fork creates an independent copy with the parent's history.
	var forked ForkSessionResponse
	h.call("session/fork", ForkSessionRequest{SessionID: s1.SessionID, Cwd: workspace, McpServers: []jsontext.Value{}}, &forked)
	if forked.SessionID == "" || forked.SessionID == s1.SessionID {
		t.Fatalf("invalid forked sessionId %q", forked.SessionID)
	}
	store, err := localfile.New(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.Items(t.Context(), session.ID(forked.SessionID), sessionstore.BeforeFirst, 20)
	if err != nil || len(page.Items) == 0 {
		t.Fatalf("forked items = %d, err = %v", len(page.Items), err)
	}
	if _, inspectErr := store.Inspect(t.Context(), session.ID(s1.SessionID)); inspectErr != nil {
		t.Fatal(inspectErr)
	}

	// Unknown session returns -32002.
	missing := h.callRaw("session/load", LoadSessionRequest{SessionID: "does-not-exist", Cwd: workspace, McpServers: []jsontext.Value{}})
	if missing.Error == nil || missing.Error.Code != ErrCodeResourceNotFound {
		t.Fatalf("unknown session error = %+v, want %d", missing.Error, ErrCodeResourceNotFound)
	}

	var closed CloseSessionResponse
	h.call("session/close", CloseSessionRequest{SessionID: s1.SessionID}, &closed)
}

func TestACPAskModePermissionRequest(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()
	markerPath := filepath.Join(workspace, "marker.txt")

	var decision atomic.Value
	decision.Store("reject_once")
	var permCalls atomic.Int64

	var step atomic.Int64
	fake := &fakeLLMClient{
		respond: func(_ context.Context, req llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			n := step.Add(1)
			switch n {
			case 1:
				return llm.Response{
					Stop: llm.StopComplete,
					Output: []llm.Item{{
						Type: llm.ItemToolCall,
						Data: llm.ToolCall{CallID: "c1", Name: "Bash", Arguments: fmt.Sprintf(`{"command":"touch %s"}`, markerPath)},
					}},
				}, nil
			case 2:
				return llm.Response{
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Denied."}}},
				}, nil
			case 3:
				return llm.Response{
					Stop: llm.StopComplete,
					Output: []llm.Item{{
						Type: llm.ItemToolCall,
						Data: llm.ToolCall{CallID: "c2", Name: "Bash", Arguments: fmt.Sprintf(`{"command":"printf ok > %s"}`, markerPath)},
					}},
				}, nil
			default:
				return llm.Response{
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Allowed."}}},
				}, nil
			}
		},
	}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
			"SHELL":           "/bin/sh",
		}),
	})
	h.mu.Lock()
	h.onReq = func(method string, _ jsontext.Value, _ jsontext.Value) (any, *RPCError) {
		if method == "session/request_permission" {
			permCalls.Add(1)
			return RequestPermissionResponse{
				Outcome: RequestPermissionOutcome{
					Outcome:  "selected",
					OptionID: decision.Load().(string),
				},
			}, nil
		}
		return nil, newRPCError(ErrCodeMethodNotFound, "unknown method")
	}
	h.mu.Unlock()

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)
	var setModeResp SetSessionModeResponse
	h.call("session/set_mode", SetSessionModeRequest{SessionID: created.SessionID, ModeID: "ask"}, &setModeResp)

	// Reject first command.
	var p1 PromptResponse
	h.call("session/prompt", PromptRequest{SessionID: created.SessionID, Prompt: []ContentBlock{{Type: "text", Text: "try 1"}}}, &p1)
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("command executed despite reject_once")
	}

	// Allow second command.
	decision.Store("allow_once")
	var p2 PromptResponse
	h.call("session/prompt", PromptRequest{SessionID: created.SessionID, Prompt: []ContentBlock{{Type: "text", Text: "try 2"}}}, &p2)
	data, err := os.ReadFile(markerPath)
	if err != nil || string(data) != "ok" {
		t.Fatalf("marker file = %q, err = %v", string(data), err)
	}
	if permCalls.Load() != 2 {
		t.Fatalf("permission calls = %d, want 2", permCalls.Load())
	}
}

func TestACPImageResourceAndLargePrompt(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	largeText := strings.Repeat("a", 150*1024)
	var seenPrompt string
	fake := &fakeLLMClient{
		respond: func(_ context.Context, req llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			for _, item := range req.Input {
				if item.Type == llm.ItemMessage {
					if msg := item.Data.(llm.Message); msg.Role == llm.RoleUser {
						seenPrompt = msg.Text
					}
				}
			}
			return llm.Response{
				Stop:   llm.StopComplete,
				Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Received."}}},
			}, nil
		},
	}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
		}),
	})

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)

	pngData := base64.StdEncoding.EncodeToString([]byte("fakepng"))
	resText := "embedded file body"
	var resp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt: []ContentBlock{
			{Type: "text", Text: largeText},
			{Type: "image", MimeType: "image/png", Data: pngData},
			{Type: "resource_link", Name: "README.md", URI: "file://" + filepath.Join(workspace, "README.md")},
			{Type: "resource", Resource: &EmbeddedResourceContents{URI: "file:///tmp/note.txt", Text: &resText}},
		},
	}, &resp)
	if resp.StopReason != StopReasonEndTurn {
		t.Fatalf("stopReason = %q", resp.StopReason)
	}
	if !strings.Contains(seenPrompt, largeText) ||
		!strings.Contains(seenPrompt, "[Attached image:") ||
		!strings.Contains(seenPrompt, "[Resource: README.md") ||
		!strings.Contains(seenPrompt, "embedded file body") {
		t.Fatalf("prompt text missing expected content blocks (len=%d)", len(seenPrompt))
	}
}
