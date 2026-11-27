package acpcli

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/providers"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// TestHelperMCPServer acts as a real stdio MCP server subprocess when
// GO_WANT_HELPER_MCP=1 is set in the environment.
func TestHelperMCPServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_MCP") != "1" {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			var req struct {
				JSONRPC string         `json:"jsonrpc"`
				ID      jsontext.Value `json:"id"`
				Method  string         `json:"method"`
				Params  struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				} `json:"params"`
			}
			if json.Unmarshal([]byte(trimmed), &req) == nil && len(req.ID) > 0 && req.Method != "" {
				var result any
				switch req.Method {
				case "initialize":
					result = map[string]any{
						"protocolVersion": mcpProtocolVersion,
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]string{"name": "helper-stdio", "version": "1.0.0"},
					}
				case "tools/list":
					result = map[string]any{
						"tools": []map[string]any{{
							"name":        "echo_upper",
							"description": "Uppercase text",
							"inputSchema": map[string]any{
								"type":       "object",
								"properties": map[string]any{"text": map[string]any{"type": "string"}},
								"required":   []string{"text"},
							},
						}},
					}
				case "tools/call":
					txt, _ := req.Params.Arguments["text"].(string)
					result = map[string]any{
						"content": []map[string]any{{"type": "text", "text": strings.ToUpper(txt)}},
					}
				default:
					result = map[string]any{}
				}
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  result,
				})
				_, _ = os.Stdout.Write(append(resp, '\n'))
			}
		}
		if err != nil {
			os.Exit(0)
		}
	}
}

func TestACPStreamingDeltasNoDuplicateAndCompactionSuppressed(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()
	unrealCfgDir := filepath.Join(configDir, "unreal-agent")
	if err := os.MkdirAll(unrealCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{"providers":{"openai":{"info":{"id":"openai","name":"OpenAI"},"models":[{"id":"gpt-6-astra","name":"GPT-6 Astra","context_window":100000,"compaction_threshold":50}]}}}`
	if err := os.WriteFile(filepath.Join(unrealCfgDir, "settings.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int64
	fake := &fakeLLMClient{
		respond: func(ctx context.Context, _ llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			switch calls.Add(1) {
			case 1:
				llm.EmitStreamDelta(ctx, llm.StreamDelta{Kind: llm.StreamDeltaReasoning, Text: "Step 1. "})
				llm.EmitStreamDelta(ctx, llm.StreamDelta{Kind: llm.StreamDeltaReasoning, Text: "Step 2."})
				llm.EmitStreamDelta(ctx, llm.StreamDelta{Kind: llm.StreamDeltaText, Text: "Hello "})
				llm.EmitStreamDelta(ctx, llm.StreamDelta{Kind: llm.StreamDeltaText, Text: "world!"})
				return llm.Response{
					ID:   "r1",
					Stop: llm.StopComplete,
					Output: []llm.Item{
						{
							Type: llm.ItemProvider,
							Data: llm.ProviderItem{
								Type:    "reasoning",
								Raw:     jsontext.Value(`{}`),
								Display: &llm.ProviderDisplay{Kind: llm.ProviderDisplayReasoning, Text: "Step 1. Step 2."},
							},
						},
						{
							Type: llm.ItemMessage,
							Data: llm.Message{Role: llm.RoleAssistant, Text: "Hello world!"},
						},
					},
					Usage: llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 25000, OutputTokens: 1000}},
				}, nil
			case 2:
				// Compaction turn: streamingAdapter must not attach an observer.
				llm.EmitStreamDelta(ctx, llm.StreamDelta{Kind: llm.StreamDeltaText, Text: "COMPACTION_SECRET"})
				return llm.Response{
					ID:     "r2",
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "COMPACTION_SECRET"}}},
					Usage:  llm.Usage{TokenUsage: llm.TokenUsage{InputTokens: 200, OutputTokens: 30}},
				}, nil
			default:
				llm.EmitStreamDelta(ctx, llm.StreamDelta{Kind: llm.StreamDeltaText, Text: "Final."})
				return llm.Response{
					ID:     "r3",
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Final."}}},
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
	h.takeUpdates()

	var p1 PromptResponse
	h.call("session/prompt", PromptRequest{SessionID: created.SessionID, Prompt: []ContentBlock{{Type: "text", Text: "go"}}}, &p1)

	var thoughts, messages strings.Builder
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		content, _ := m["content"].(map[string]any)
		txt, _ := content["text"].(string)
		switch kind {
		case "agent_thought_chunk":
			thoughts.WriteString(txt)
		case "agent_message_chunk":
			messages.WriteString(txt)
		}
	}
	if thoughts.String() != "Step 1. Step 2." {
		t.Fatalf("thoughts = %q, want exact non-duplicated %q", thoughts.String(), "Step 1. Step 2.")
	}
	if messages.String() != "Hello world!" {
		t.Fatalf("messages = %q, want exact non-duplicated %q", messages.String(), "Hello world!")
	}

	var p2 PromptResponse
	h.call("session/prompt", PromptRequest{SessionID: created.SessionID, Prompt: []ContentBlock{{Type: "text", Text: "next"}}}, &p2)
	var m2 strings.Builder
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		if kind == "agent_message_chunk" {
			content, _ := m["content"].(map[string]any)
			txt, _ := content["text"].(string)
			m2.WriteString(txt)
		}
	}
	if m2.String() != "Final." {
		t.Fatalf("turn 2 messages = %q, want %q", m2.String(), "Final.")
	}
}

func TestACPMCPStdioAndHTTP(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	// HTTP Streamable MCP server responding over SSE with custom auth header verification.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mcp-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     jsontext.Value `json:"id"`
			Method string         `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "mcp-http-1")
			result = map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{{
					"name":        "add_nums",
					"description": "Add two numbers",
					"inputSchema": map[string]any{
						"type":       "object",
						"properties": map[string]any{"a": map[string]any{"type": "number"}, "b": map[string]any{"type": "number"}},
					},
				}},
			}
		case "tools/call":
			a, _ := req.Params.Arguments["a"].(float64)
			b, _ := req.Params.Arguments["b"].(float64)
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("sum=%v", a+b)}},
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
	}))
	defer httpSrv.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var step atomic.Int64
	fake := &fakeLLMClient{
		respond: func(_ context.Context, req llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			switch step.Add(1) {
			case 1:
				var toolNames []string
				for _, td := range req.Tools {
					toolNames = append(toolNames, td.Name)
				}
				if !containsString(toolNames, "mcp__stdio_helper__echo_upper") || !containsString(toolNames, "mcp__http_math__add_nums") {
					return llm.Response{}, fmt.Errorf("missing expected MCP tools in %v", toolNames)
				}
				return llm.Response{
					Stop: llm.StopComplete,
					Output: []llm.Item{
						{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "m1", Name: "mcp__stdio_helper__echo_upper", Arguments: `{"text":"hello"}`}},
						{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "m2", Name: "mcp__http_math__add_nums", Arguments: `{"a":2,"b":5}`}},
					},
				}, nil
			default:
				var outs []string
				for _, it := range req.Input {
					if it.Type == llm.ItemToolResult {
						tr := it.Data.(llm.ToolResult)
						for _, o := range tr.Output {
							outs = append(outs, o.Value)
						}
					}
				}
				joined := strings.Join(outs, "|")
				if !strings.Contains(joined, "HELLO") || !strings.Contains(joined, "sum=7") {
					return llm.Response{}, fmt.Errorf("unexpected MCP outputs: %q", joined)
				}
				return llm.Response{
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Both MCP tools worked."}}},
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

	stdioRaw, _ := json.Marshal(map[string]any{
		"name":    "stdio_helper",
		"command": exe,
		"args":    []string{"-test.run=^TestHelperMCPServer$"},
		"env":     []map[string]string{{"name": "GO_WANT_HELPER_MCP", "value": "1"}},
	})
	httpRaw, _ := json.Marshal(map[string]any{
		"type":    "http",
		"name":    "http_math",
		"url":     httpSrv.URL,
		"headers": []map[string]string{{"name": "Authorization", "value": "Bearer mcp-secret"}},
	})

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{
		Cwd:        workspace,
		McpServers: []jsontext.Value{stdioRaw, httpRaw},
	}, &created)

	// Verify MCP credentials/env are NOT persisted to .acp.json metadata.
	metaBytes, err := os.ReadFile(filepath.Join(sessionDir, created.SessionID+sessionMetaSuffix))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(metaBytes), "mcp-secret") {
		t.Fatalf("MCP auth secret persisted to session metadata!")
	}

	var pResp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "call mcp tools"}},
	}, &pResp)
	if pResp.StopReason != StopReasonEndTurn {
		t.Fatalf("stopReason = %q", pResp.StopReason)
	}

	var sawStdioPatch, sawHTTPPatch bool
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		if kind == "tool_call_update" && m["status"] == "completed" {
			rawOut, _ := m["rawOutput"].(map[string]any)
			out, _ := rawOut["output"].(string)
			if out == "HELLO" {
				sawStdioPatch = true
			}
			if out == "sum=7" {
				sawHTTPPatch = true
			}
		}
	}
	if !sawStdioPatch || !sawHTTPPatch {
		t.Fatalf("missing MCP tool patches: stdio=%v http=%v", sawStdioPatch, sawHTTPPatch)
	}
}

func TestACPDAGPlanUpdates(t *testing.T) {
	workspace := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	var step atomic.Int64
	fake := &fakeLLMClient{
		respond: func(_ context.Context, _ llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			switch step.Add(1) {
			case 1:
				return llm.Response{
					Stop: llm.StopComplete,
					Output: []llm.Item{{
						Type: llm.ItemToolCall,
						Data: llm.ToolCall{
							CallID: "d1",
							Name:   "DAG",
							Arguments: `{
								"action":"start",
								"name":"check",
								"nodes":[{"id":"n1","title":"Echo step","kind":"shell","command":"printf ok"}]
							}`,
						},
					}},
				}, nil
			case 2:
				return llm.Response{
					Stop: llm.StopComplete,
					Output: []llm.Item{{
						Type: llm.ItemToolCall,
						Data: llm.ToolCall{CallID: "d2", Name: "DAG", Arguments: `{"action":"wait"}`},
					}},
				}, nil
			default:
				return llm.Response{
					Stop:   llm.StopComplete,
					Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "DAG done."}}},
				}, nil
			}
		},
	}

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		EnableDAG:        true,
		Providers:        testProvidersWithFake(fake),
		Getenv: testEnv(map[string]string{
			"XDG_CONFIG_HOME": configDir,
			"OPENAI_API_KEY":  "sk-test",
			"SHELL":           "/bin/sh",
		}),
	})

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)
	h.takeUpdates()

	var resp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "run dag"}},
	}, &resp)

	var sawCompletedPlan bool
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		if kind == "plan" {
			entries, _ := m["entries"].([]any)
			for _, e := range entries {
				em, _ := e.(map[string]any)
				if em["status"] == "completed" && strings.Contains(fmt.Sprint(em["content"]), "[n1] Echo step") {
					sawCompletedPlan = true
				}
			}
		}
	}
	if !sawCompletedPlan {
		t.Fatalf("did not observe completed plan update for DAG node n1")
	}
}

func TestACPAskModeExactToolCallIDAndSkillsAndDotEnvAndLifecycle(t *testing.T) {
	workspace := t.TempDir()
	homeDir := t.TempDir()
	sessionDir, configDir := t.TempDir(), t.TempDir()

	// Write workspace .env unlocking fireworks provider for this workspace.
	if err := os.WriteFile(filepath.Join(workspace, ".env"), []byte("FIREWORKS_API_KEY=fw-workspace-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write multi-root skills with precedence test (.harness overrides .agents on same name).
	writeSkill := func(root, folder, name, desc string) {
		dir := filepath.Join(root, folder)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\nInstructions for %s\n", name, desc, name)
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill(filepath.Join(workspace, ".harness", "skills"), "shared", "shared-skill", "harness wins")
	writeSkill(filepath.Join(workspace, ".agents", "skills"), "shared", "shared-skill", "agents shadowed")
	writeSkill(filepath.Join(workspace, ".claude", "skills"), "claude-only", "claude-skill", "from claude dir")
	writeSkill(filepath.Join(homeDir, ".agents", "skills"), "user-only", "user-skill", "from user agents")

	var mu sync.Mutex
	var permToolCallID string
	var step atomic.Int64
	fake := &fakeLLMClient{
		respond: func(_ context.Context, req llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			if step.Add(1) == 1 {
				sys := req.Input[0].Data.(llm.Message).Text
				if !strings.Contains(sys, "harness wins") ||
					strings.Contains(sys, "agents shadowed") ||
					!strings.Contains(sys, "claude-skill") ||
					!strings.Contains(sys, "user-skill") {
					return llm.Response{}, fmt.Errorf("unexpected skill resolution in system prompt:\n%s", sys)
				}
				return llm.Response{
					Stop: llm.StopComplete,
					Output: []llm.Item{{
						Type: llm.ItemToolCall,
						Data: llm.ToolCall{CallID: "perm-call-1", Name: "Bash", Arguments: `{"command":"printf yes"}`},
					}},
				}, nil
			}
			return llm.Response{
				Stop:   llm.StopComplete,
				Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Done."}}},
			}, nil
		},
	}

	provs := append(testProvidersWithFake(fake), providers.Provider{
		Name:              "fireworks",
		BaseURL:           "https://example.invalid/fw",
		DefaultModel:      "accounts/fireworks/models/glm-5p3",
		APIKeyEnvironment: "FIREWORKS_API_KEY",
		NewClient: func(_, _ string, _ int, _ func(string) string) (providers.Client, error) {
			return fake, nil
		},
	})

	h := startTestServer(t, Options{
		SessionDirectory: sessionDir,
		EnableDAG:        true,
		Providers:        provs,
		Getenv: testEnv(map[string]string{
			"HOME":            homeDir,
			"XDG_CONFIG_HOME": configDir,
			"SHELL":           "/bin/sh",
		}),
	})
	h.mu.Lock()
	h.onReq = func(method string, _ jsontext.Value, params jsontext.Value) (any, *RPCError) {
		if method == "session/request_permission" {
			var req RequestPermissionRequest
			_ = json.Unmarshal(params, &req)
			mu.Lock()
			permToolCallID = req.ToolCall.ToolCallID
			mu.Unlock()
			return RequestPermissionResponse{
				Outcome: RequestPermissionOutcome{Outcome: "selected", OptionID: "allow_once"},
			}, nil
		}
		return nil, newRPCError(ErrCodeMethodNotFound, "unknown")
	}
	h.mu.Unlock()

	var created NewSessionResponse
	h.call("session/new", NewSessionRequest{Cwd: workspace, McpServers: []jsontext.Value{}}, &created)

	// Workspace .env unlocked fireworks in configOptions!
	if created.Models == nil || !strings.HasPrefix(created.Models.CurrentModelID, "fireworks/") {
		t.Fatalf("workspace .env did not unlock fireworks default, got %+v", created.Models)
	}

	// Verify /status responds without invoking LLM.
	var statusResp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "/status"}},
	}, &statusResp)
	if fake.calls != 0 {
		t.Fatalf("/status should not call LLM, calls=%d", fake.calls)
	}
	var sawStatus bool
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		if kind == "agent_message_chunk" {
			content, _ := m["content"].(map[string]any)
			if txt, _ := content["text"].(string); strings.Contains(txt, "Unreal Agent Status") && strings.Contains(txt, "3 skills") {
				sawStatus = true
			}
		}
	}
	if !sawStatus {
		t.Fatalf("missing /status output with 3 skills")
	}

	// Test exact toolCallId matching in ask mode.
	var modeResp SetSessionModeResponse
	h.call("session/set_mode", SetSessionModeRequest{SessionID: created.SessionID, ModeID: "ask"}, &modeResp)
	var pResp PromptResponse
	h.call("session/prompt", PromptRequest{
		SessionID: created.SessionID,
		Prompt:    []ContentBlock{{Type: "text", Text: "run bash"}},
	}, &pResp)

	var announcedToolCallID string
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		if kind == "tool_call" {
			announcedToolCallID, _ = m["toolCallId"].(string)
		}
	}
	mu.Lock()
	gotPermID := permToolCallID
	mu.Unlock()
	if announcedToolCallID == "" || gotPermID != announcedToolCallID {
		t.Fatalf("permission toolCallId = %q, want exact match with tool_call %q", gotPermID, announcedToolCallID)
	}

	// Test session/set_title + session_info_update.
	newTitle := "Custom Session Title"
	var titleResp SetSessionTitleResponse
	h.call("session/set_title", SetSessionTitleRequest{SessionID: created.SessionID, Title: &newTitle}, &titleResp)
	var sawTitleUpdate bool
	for _, u := range h.takeUpdates() {
		kind, m := decodeUpdateType(t, u.Update)
		if kind == "session_info_update" && m["title"] == newTitle {
			sawTitleUpdate = true
		}
	}
	if !sawTitleUpdate {
		t.Fatalf("missing session_info_update for set_title")
	}

	// Test session/delete removes persisted session files cleanly.
	var delResp DeleteSessionResponse
	h.call("session/delete", DeleteSessionRequest{SessionID: created.SessionID}, &delResp)
	store, err := localfile.New(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Inspect(t.Context(), session.ID(created.SessionID)); err == nil {
		t.Fatalf("deleted session still exists in localfile store")
	}
	var listed ListSessionsResponse
	h.call("session/list", ListSessionsRequest{}, &listed)
	for _, item := range listed.Sessions {
		if item.SessionID == created.SessionID {
			t.Fatalf("deleted session still returned by session/list")
		}
	}
	_ = sessionstore.BeforeFirst
}

func containsString(haystack []string, needle string) bool {
	for _, item := range haystack {
		if item == needle {
			return true
		}
	}
	return false
}
