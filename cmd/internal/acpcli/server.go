package acpcli

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/cmd/internal/dag"
	"github.com/unreallabsai/unreal-agent/cmd/internal/providers"
	"github.com/unreallabsai/unreal-agent/cmd/internal/xdgpath"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/coordinator"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/bash"
	"github.com/unreallabsai/unreal-agent/harness/tool/viewimage"
)

const defaultSystemPrompt = `You are an AI agent running inside an ACP-compatible workspace.

## Guidelines
- Work inside the configured workspace directory.
- Inspect existing files and tests before making changes.
`

const (
	sessionMetaSuffix  = ".acp.json"
	cancelHardTimeout  = 5 * time.Second
	replayHistoryLimit = 256
)

// Options configures the ACP server.
type Options struct {
	Provider              string
	Model                 string
	Effort                string
	BaseURL               string
	SessionDirectory      string
	MaxAttempts           int
	ToolHeartbeatInterval time.Duration
	PermissionMode        string
	EnableDAG             bool
	Providers             []providers.Provider
	Getenv                func(string) string
	Version               string
}

type sessionMeta struct {
	Cwd                   string              `json:"cwd"`
	AdditionalDirectories []string            `json:"additionalDirectories,omitzero"`
	Title                 string              `json:"title,omitzero"`
	Provider              string              `json:"provider"`
	Model                 string              `json:"model"`
	Effort                llm.ReasoningEffort `json:"effort"`
	Mode                  string              `json:"mode"`
	SystemPrompt          string              `json:"systemPrompt,omitzero"`
	UpdatedAt             string              `json:"updatedAt"`
}

type activePrompt struct {
	mu        sync.Mutex
	cancelled bool
	inputs    *inbox.Inbox
	runCancel context.CancelFunc
	hardSent  bool
}

func (a *activePrompt) setInbox(inputs *inbox.Inbox) {
	a.mu.Lock()
	alreadyCancelled := a.cancelled
	a.inputs = inputs
	a.mu.Unlock()
	if alreadyCancelled {
		a.triggerCancel()
	}
}

func (a *activePrompt) triggerCancel() {
	a.mu.Lock()
	a.cancelled = true
	inputs := a.inputs
	cancel := a.runCancel
	alreadyHard := a.hardSent
	if inputs != nil && !alreadyHard {
		a.hardSent = true
	}
	a.mu.Unlock()

	if inputs != nil && !alreadyHard {
		payload, err := json.Marshal(inbox.ControlMessage{
			Mode:   inbox.StopHard,
			Reason: "ACP session/cancel",
		})
		if err == nil {
			_ = inputs.Submit(context.Background(), inbox.Input{
				ID:      inbox.ID(uuid.New().String()),
				Kind:    inbox.InputControl,
				Payload: payload,
			})
		}
		time.AfterFunc(cancelHardTimeout, func() {
			if cancel != nil {
				cancel()
			}
		})
		return
	}
	if inputs == nil && cancel != nil {
		cancel()
	}
}

func (a *activePrompt) isCancelled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cancelled
}

type acpSession struct {
	id                    string
	cwd                   string
	additionalDirectories []string
	title                 string
	providerName          string
	modelID               string
	effort                llm.ReasoningEffort
	mode                  string
	systemPrompt          string
	updatedAt             time.Time
	catalog               modelCatalog
	mcp                   *mcpSessionManager
	active                *activePrompt
}

// Server implements ACP v1 over an rpcConn.
type Server struct {
	opts           Options
	storeDirectory string
	pinnedProvider string
	explicitModel  string
	explicitEffort string
	catalog        modelCatalog
	conn           *rpcConn

	mu       sync.Mutex
	sessions map[string]*acpSession
}

// Serve runs an ACP v1 server on input/output until EOF or context cancellation.
func Serve(ctx context.Context, input io.Reader, output, stderr io.Writer, opts Options) error {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if len(opts.Providers) == 0 {
		opts.Providers = providers.Default()
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = responsesapi.DefaultMaxAttempts
	}
	if opts.ToolHeartbeatInterval < 0 {
		return errors.New("tool heartbeat interval must not be negative")
	}
	if opts.PermissionMode == "" {
		opts.PermissionMode = modeFullAccess
	}
	if !validPermissionMode(opts.PermissionMode) {
		return fmt.Errorf("unsupported permission mode %q; must be %q or %q", opts.PermissionMode, modeFullAccess, modeAsk)
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}

	storeDir, err := resolveSessionDirectory(opts.SessionDirectory, opts.Getenv)
	if err != nil {
		return err
	}
	if _, err := localfile.New(storeDir); err != nil {
		return fmt.Errorf("open session directory: %w", err)
	}

	pinnedProvider := strings.TrimSpace(opts.Provider)
	if pinnedProvider == "" {
		pinnedProvider = strings.TrimSpace(opts.Getenv("UNREAL_HARNESS_LLM_PROVIDER"))
	}
	explicitModel := strings.TrimSpace(opts.Model)
	if explicitModel == "" {
		explicitModel = strings.TrimSpace(opts.Getenv("UNREAL_HARNESS_LLM_MODEL"))
	}
	explicitEffort := strings.TrimSpace(opts.Effort)
	if explicitEffort == "" {
		explicitEffort = strings.TrimSpace(opts.Getenv("UNREAL_HARNESS_LLM_REASONING_EFFORT"))
	}

	catalog, err := loadCatalog(opts.Providers, pinnedProvider, explicitModel, explicitEffort, opts.Getenv)
	if err != nil {
		return err
	}

	srv := &Server{
		opts:           opts,
		storeDirectory: storeDir,
		pinnedProvider: pinnedProvider,
		explicitModel:  explicitModel,
		explicitEffort: explicitEffort,
		catalog:        catalog,
		sessions:       make(map[string]*acpSession),
	}
	srv.conn = newRPCConn(input, output, stderr, srv)
	defer srv.closeAllSessions()
	return srv.conn.Serve(ctx)
}

func (s *Server) closeAllSessions() {
	s.mu.Lock()
	sessions := make([]*acpSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	clear(s.sessions)
	s.mu.Unlock()
	for _, sess := range sessions {
		if sess.active != nil {
			sess.active.triggerCancel()
		}
		if sess.mcp != nil {
			_ = sess.mcp.Close()
		}
	}
}

func resolveSessionDirectory(configured string, getenv func(string) string) (string, error) {
	if configured = strings.TrimSpace(configured); configured != "" {
		return filepath.Abs(configured)
	}
	directory, err := xdgpath.SessionDirectory(getenv)
	if err != nil {
		return "", fmt.Errorf("%w; specify -session-directory to override", err)
	}
	return directory, nil
}

func (s *Server) HandleRequest(ctx context.Context, method string, params jsontext.Value) (any, *RPCError) {
	switch method {
	case "initialize":
		return s.handleInitialize(params)
	case "authenticate":
		return s.handleAuthenticate(params)
	case "session/new":
		return s.handleSessionNew(ctx, params)
	case "session/load":
		return s.handleSessionLoad(ctx, params)
	case "session/resume":
		return s.handleSessionResume(ctx, params)
	case "session/fork":
		return s.handleSessionFork(ctx, params)
	case "session/list":
		return s.handleSessionList(ctx, params)
	case "session/close":
		return s.handleSessionClose(params)
	case "session/delete":
		return s.handleSessionDelete(ctx, params)
	case "session/set_title":
		return s.handleSetTitle(ctx, params)
	case "session/set_config_option":
		return s.handleSetConfigOption(params)
	case "session/set_model":
		return s.handleSetModel(params)
	case "session/set_mode":
		return s.handleSetMode(params)
	case "session/prompt":
		return s.handlePrompt(ctx, params)
	default:
		return nil, newRPCError(ErrCodeMethodNotFound, fmt.Sprintf("method %q not found", method))
	}
}

func (s *Server) HandleNotification(_ context.Context, method string, params jsontext.Value) {
	if method != "session/cancel" {
		return
	}
	var req CancelNotification
	if err := json.Unmarshal(params, &req); err != nil || strings.TrimSpace(req.SessionID) == "" {
		return
	}
	s.cancelSession(req.SessionID)
}

func (s *Server) handleInitialize(params jsontext.Value) (InitializeResponse, *RPCError) {
	var req InitializeRequest
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &req); err != nil {
			return InitializeResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode initialize params: %v", err))
		}
	}
	title := "Unreal Agent"
	return InitializeResponse{
		ProtocolVersion: ProtocolVersion,
		AgentCapabilities: AgentCapabilities{
			LoadSession: true,
			PromptCapabilities: PromptCapabilities{
				Image:           true,
				Audio:           false,
				EmbeddedContext: true,
			},
			McpCapabilities: McpCapabilities{
				HTTP: true,
				SSE:  false,
			},
			SessionCapabilities: SessionCapabilities{
				List:                  &EmptyCapability{},
				Delete:                &EmptyCapability{},
				Resume:                &EmptyCapability{},
				Fork:                  &EmptyCapability{},
				Close:                 &EmptyCapability{},
				AdditionalDirectories: &EmptyCapability{},
				SystemPrompt:          &EmptyCapability{},
			},
		},
		AuthMethods: []AuthMethod{},
		AgentInfo: &Implementation{
			Name:    "unreal-agent-runner",
			Title:   &title,
			Version: s.opts.Version,
		},
	}, nil
}

func (s *Server) handleAuthenticate(params jsontext.Value) (AuthenticateResponse, *RPCError) {
	var req AuthenticateRequest
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &req); err != nil {
			return AuthenticateResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode authenticate params: %v", err))
		}
	}
	return AuthenticateResponse{}, nil
}

func (s *Server) workspaceCatalog(cwd string) modelCatalog {
	getenv := layeredGetenv(cwd, s.opts.Getenv)
	loaded, err := loadCatalog(s.opts.Providers, s.pinnedProvider, s.explicitModel, s.explicitEffort, getenv)
	if err != nil {
		return s.catalog
	}
	return loaded
}

func (s *Server) sessionCatalog(sess *acpSession) modelCatalog {
	if len(sess.catalog.availableProviders) > 0 {
		return sess.catalog
	}
	return s.catalog
}

func (s *Server) handleSessionNew(ctx context.Context, params jsontext.Value) (NewSessionResponse, *RPCError) {
	var req NewSessionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return NewSessionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/new params: %v", err))
	}
	cwd, err := validateWorkspaceDir(req.Cwd)
	if err != nil {
		return NewSessionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}
	extraDirs, err := validateAdditionalDirs(req.AdditionalDirectories)
	if err != nil {
		return NewSessionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}
	systemPrompt, rpcErr := systemPromptFromRequest(defaultSystemPrompt, req.SystemPrompt)
	if rpcErr != nil {
		return NewSessionResponse{}, rpcErr
	}

	mcpMgr := newMCPSessionManager()
	if err := mcpMgr.Sync(ctx, cwd, req.McpServers, s.conn.stderr); err != nil {
		_ = mcpMgr.Close()
		var re *RPCError
		if errors.As(err, &re) {
			return NewSessionResponse{}, re
		}
		return NewSessionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}

	cat := s.workspaceCatalog(cwd)
	store, err := localfile.New(s.storeDirectory)
	if err != nil {
		_ = mcpMgr.Close()
		return NewSessionResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	sid := uuid.New().String()
	if _, err := store.Create(ctx, session.ID(sid)); err != nil {
		_ = mcpMgr.Close()
		return NewSessionResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("create session: %v", err))
	}

	sess := &acpSession{
		id:                    sid,
		cwd:                   cwd,
		additionalDirectories: extraDirs,
		providerName:          cat.defaultProvider,
		modelID:               cat.defaultModelID,
		effort:                cat.defaultEffort,
		mode:                  s.opts.PermissionMode,
		systemPrompt:          systemPrompt,
		updatedAt:             time.Now().UTC(),
		catalog:               cat,
		mcp:                   mcpMgr,
	}
	if err := s.saveSessionMeta(sess); err != nil {
		_ = mcpMgr.Close()
		return NewSessionResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}

	s.mu.Lock()
	s.sessions[sid] = sess
	s.mu.Unlock()

	s.emitAvailableCommands(sid)

	return NewSessionResponse{
		SessionID:     sid,
		Modes:         buildModeState(sess.mode),
		Models:        cat.buildModelState(sess.providerName, sess.modelID),
		ConfigOptions: cat.buildConfigOptions(sess.providerName, sess.modelID, sess.effort, sess.mode),
	}, nil
}

func (s *Server) handleSessionLoad(ctx context.Context, params jsontext.Value) (LoadSessionResponse, *RPCError) {
	var req LoadSessionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return LoadSessionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/load params: %v", err))
	}
	sess, rpcErr := s.attachExistingSession(ctx, req.SessionID, req.Cwd, req.AdditionalDirectories, req.McpServers, req.SystemPrompt)
	if rpcErr != nil {
		return LoadSessionResponse{}, rpcErr
	}

	if err := s.replaySessionHistory(ctx, sess); err != nil {
		return LoadSessionResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("replay session %q: %v", sess.id, err))
	}
	s.emitAvailableCommands(sess.id)

	cat := s.sessionCatalog(sess)
	return LoadSessionResponse{
		Modes:         buildModeState(sess.mode),
		Models:        cat.buildModelState(sess.providerName, sess.modelID),
		ConfigOptions: cat.buildConfigOptions(sess.providerName, sess.modelID, sess.effort, sess.mode),
	}, nil
}

func (s *Server) handleSessionResume(ctx context.Context, params jsontext.Value) (ResumeSessionResponse, *RPCError) {
	var req ResumeSessionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return ResumeSessionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/resume params: %v", err))
	}
	sess, rpcErr := s.attachExistingSession(ctx, req.SessionID, req.Cwd, req.AdditionalDirectories, req.McpServers, req.SystemPrompt)
	if rpcErr != nil {
		return ResumeSessionResponse{}, rpcErr
	}
	cat := s.sessionCatalog(sess)
	return ResumeSessionResponse{
		Modes:         buildModeState(sess.mode),
		Models:        cat.buildModelState(sess.providerName, sess.modelID),
		ConfigOptions: cat.buildConfigOptions(sess.providerName, sess.modelID, sess.effort, sess.mode),
	}, nil
}

func (s *Server) handleSessionFork(ctx context.Context, params jsontext.Value) (ForkSessionResponse, *RPCError) {
	var req ForkSessionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return ForkSessionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/fork params: %v", err))
	}
	parentID := strings.TrimSpace(req.SessionID)
	if parentID == "" {
		return ForkSessionResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}
	cwd, err := validateWorkspaceDir(req.Cwd)
	if err != nil {
		return ForkSessionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}
	extraDirs, err := validateAdditionalDirs(req.AdditionalDirectories)
	if err != nil {
		return ForkSessionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}

	parentSess, rpcErr := s.getOrLoadSession(ctx, parentID)
	if rpcErr != nil {
		return ForkSessionResponse{}, rpcErr
	}

	mcpMgr := newMCPSessionManager()
	if err := mcpMgr.Sync(ctx, cwd, req.McpServers, s.conn.stderr); err != nil {
		_ = mcpMgr.Close()
		var re *RPCError
		if errors.As(err, &re) {
			return ForkSessionResponse{}, re
		}
		return ForkSessionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}

	store, err := localfile.New(s.storeDirectory)
	if err != nil {
		_ = mcpMgr.Close()
		return ForkSessionResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	lastTurnID, err := lastSessionTurnID(ctx, store, session.ID(parentID))
	if err != nil {
		_ = mcpMgr.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return ForkSessionResponse{}, newRPCError(ErrCodeResourceNotFound, fmt.Sprintf("session %q not found", parentID))
		}
		return ForkSessionResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("inspect parent session %q: %v", parentID, err))
	}

	newID := uuid.New().String()
	if lastTurnID == "" {
		if _, err := store.Create(ctx, session.ID(newID)); err != nil {
			_ = mcpMgr.Close()
			return ForkSessionResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("create forked session: %v", err))
		}
	} else {
		if _, err := store.Fork(ctx, session.ID(newID), session.ID(parentID), lastTurnID); err != nil {
			_ = mcpMgr.Close()
			return ForkSessionResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("fork session %q: %v", parentID, err))
		}
	}

	systemPrompt, rpcErr := systemPromptFromRequest(parentSess.systemPrompt, req.SystemPrompt)
	if rpcErr != nil {
		_ = mcpMgr.Close()
		return ForkSessionResponse{}, rpcErr
	}
	cat := s.workspaceCatalog(cwd)
	forked := &acpSession{
		id:                    newID,
		cwd:                   cwd,
		additionalDirectories: extraDirs,
		title:                 parentSess.title,
		providerName:          parentSess.providerName,
		modelID:               parentSess.modelID,
		effort:                parentSess.effort,
		mode:                  parentSess.mode,
		systemPrompt:          systemPrompt,
		updatedAt:             time.Now().UTC(),
		catalog:               cat,
		mcp:                   mcpMgr,
	}
	if err := s.saveSessionMeta(forked); err != nil {
		_ = mcpMgr.Close()
		return ForkSessionResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}

	s.mu.Lock()
	s.sessions[newID] = forked
	s.mu.Unlock()

	s.emitAvailableCommands(newID)

	return ForkSessionResponse{
		SessionID:     newID,
		Modes:         buildModeState(forked.mode),
		Models:        cat.buildModelState(forked.providerName, forked.modelID),
		ConfigOptions: cat.buildConfigOptions(forked.providerName, forked.modelID, forked.effort, forked.mode),
	}, nil
}

func (s *Server) handleSessionList(ctx context.Context, params jsontext.Value) (ListSessionsResponse, *RPCError) {
	var req ListSessionsRequest
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &req); err != nil {
			return ListSessionsResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/list params: %v", err))
		}
	}
	filterCwd := ""
	if req.Cwd != nil && strings.TrimSpace(*req.Cwd) != "" {
		abs, err := filepath.Abs(strings.TrimSpace(*req.Cwd))
		if err != nil {
			return ListSessionsResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("invalid cwd filter: %v", err))
		}
		filterCwd = abs
	}

	store, err := localfile.New(s.storeDirectory)
	if err != nil {
		return ListSessionsResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	list, err := store.ListSessions(ctx)
	if err != nil {
		return ListSessionsResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("list sessions: %v", err))
	}

	sessions := make([]SessionInfo, 0, len(list))
	for _, item := range list {
		meta, err := s.readSessionMeta(string(item.ID))
		if err != nil {
			// Skip non-ACP sessions so SessionInfo.Cwd is always valid.
			continue
		}
		if filterCwd != "" && meta.Cwd != filterCwd {
			continue
		}
		updated := item.LastUpdatedAt.UTC().Format(time.RFC3339)
		if meta.UpdatedAt != "" {
			updated = meta.UpdatedAt
		}
		sessions = append(sessions, SessionInfo{
			SessionID:             string(item.ID),
			Cwd:                   meta.Cwd,
			AdditionalDirectories: meta.AdditionalDirectories,
			Title:                 strPtr(meta.Title),
			UpdatedAt:             strPtr(updated),
		})
	}
	slices.SortFunc(sessions, func(a, b SessionInfo) int {
		at, bt := "", ""
		if a.UpdatedAt != nil {
			at = *a.UpdatedAt
		}
		if b.UpdatedAt != nil {
			bt = *b.UpdatedAt
		}
		return cmp.Compare(bt, at)
	})
	return ListSessionsResponse{Sessions: sessions}, nil
}

func (s *Server) handleSessionClose(params jsontext.Value) (CloseSessionResponse, *RPCError) {
	var req CloseSessionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return CloseSessionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/close params: %v", err))
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		return CloseSessionResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}

	s.mu.Lock()
	sess := s.sessions[sid]
	delete(s.sessions, sid)
	s.mu.Unlock()
	if sess != nil {
		if sess.active != nil {
			sess.active.triggerCancel()
		}
		if sess.mcp != nil {
			_ = sess.mcp.Close()
		}
	}
	return CloseSessionResponse{}, nil
}

func (s *Server) handleSessionDelete(ctx context.Context, params jsontext.Value) (DeleteSessionResponse, *RPCError) {
	var req DeleteSessionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return DeleteSessionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/delete params: %v", err))
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		return DeleteSessionResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}

	store, err := localfile.New(s.storeDirectory)
	if err != nil {
		return DeleteSessionResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	if _, err := store.Inspect(ctx, session.ID(sid)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return DeleteSessionResponse{}, newRPCError(ErrCodeResourceNotFound, fmt.Sprintf("session %q not found", sid))
		}
		return DeleteSessionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("inspect session %q: %v", sid, err))
	}

	s.mu.Lock()
	sess := s.sessions[sid]
	delete(s.sessions, sid)
	s.mu.Unlock()
	if sess != nil {
		if sess.active != nil {
			sess.active.triggerCancel()
		}
		if sess.mcp != nil {
			_ = sess.mcp.Close()
		}
	}

	_ = os.Remove(filepath.Join(s.storeDirectory, sid+".session.jsonl"))
	_ = os.Remove(s.metaPath(sid))
	_ = os.RemoveAll(filepath.Join(s.storeDirectory, "operations", sid))
	return DeleteSessionResponse{}, nil
}

func (s *Server) handleSetTitle(ctx context.Context, params jsontext.Value) (SetSessionTitleResponse, *RPCError) {
	var req SetSessionTitleRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return SetSessionTitleResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/set_title params: %v", err))
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		return SetSessionTitleResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}
	sess, rpcErr := s.getOrLoadSession(ctx, sid)
	if rpcErr != nil {
		return SetSessionTitleResponse{}, rpcErr
	}

	title := ""
	if req.Title != nil {
		title = strings.TrimSpace(*req.Title)
	}
	now := time.Now().UTC()
	s.mu.Lock()
	sess.title = title
	sess.updatedAt = now
	err := s.saveSessionMeta(sess)
	s.mu.Unlock()
	if err != nil {
		return SetSessionTitleResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}

	updatedAt := now.Format(time.RFC3339)
	_ = s.conn.Notify("session/update", SessionNotification{
		SessionID: sid,
		Update: SessionInfoUpdate{
			SessionUpdate: "session_info_update",
			Title:         &title,
			UpdatedAt:     &updatedAt,
		},
	})
	return SetSessionTitleResponse{}, nil
}

func (s *Server) handleSetConfigOption(params jsontext.Value) (SetSessionConfigOptionResponse, *RPCError) {
	var req SetSessionConfigOptionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/set_config_option params: %v", err))
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}
	var strVal string
	if err := json.Unmarshal(req.Value, &strVal); err != nil {
		return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, "config option value must be a string")
	}

	sess, rpcErr := s.getOrLoadSession(context.Background(), sid)
	if rpcErr != nil {
		return SetSessionConfigOptionResponse{}, rpcErr
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cat := s.sessionCatalog(sess)
	switch req.ConfigID {
	case configIDModel:
		pName, mID, err := resolveModelSelection(strVal, sess.providerName, cat.pinnedProvider, s.opts.Providers)
		if err != nil {
			var re *RPCError
			if errors.As(err, &re) {
				return SetSessionConfigOptionResponse{}, re
			}
			return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
		}
		sess.providerName = pName
		sess.modelID = mID
	case configIDThoughtLevel:
		if !providerSupportsReasoning(sess.providerName) {
			return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("provider %q does not support %s", sess.providerName, configIDThoughtLevel))
		}
		effort, err := parseReasoningEffort(strVal)
		if err != nil {
			return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
		}
		sess.effort = effort
	case configIDMode:
		if !validPermissionMode(strVal) {
			return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("unsupported mode %q", strVal))
		}
		sess.mode = strVal
	default:
		return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("unknown configId %q", req.ConfigID))
	}
	sess.updatedAt = time.Now().UTC()
	if err := s.saveSessionMeta(sess); err != nil {
		return SetSessionConfigOptionResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	return SetSessionConfigOptionResponse{
		ConfigOptions: cat.buildConfigOptions(sess.providerName, sess.modelID, sess.effort, sess.mode),
	}, nil
}

func (s *Server) handleSetModel(params jsontext.Value) (SetSessionModelResponse, *RPCError) {
	var req SetSessionModelRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return SetSessionModelResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/set_model params: %v", err))
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		return SetSessionModelResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}
	sess, rpcErr := s.getOrLoadSession(context.Background(), sid)
	if rpcErr != nil {
		return SetSessionModelResponse{}, rpcErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cat := s.sessionCatalog(sess)
	pName, mID, err := resolveModelSelection(req.ModelID, sess.providerName, cat.pinnedProvider, s.opts.Providers)
	if err != nil {
		var re *RPCError
		if errors.As(err, &re) {
			return SetSessionModelResponse{}, re
		}
		return SetSessionModelResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}
	sess.providerName = pName
	sess.modelID = mID
	sess.updatedAt = time.Now().UTC()
	if err := s.saveSessionMeta(sess); err != nil {
		return SetSessionModelResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	return SetSessionModelResponse{}, nil
}

func (s *Server) handleSetMode(params jsontext.Value) (SetSessionModeResponse, *RPCError) {
	var req SetSessionModeRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return SetSessionModeResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/set_mode params: %v", err))
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		return SetSessionModeResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}
	if !validPermissionMode(req.ModeID) {
		return SetSessionModeResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("unsupported mode %q", req.ModeID))
	}
	sess, rpcErr := s.getOrLoadSession(context.Background(), sid)
	if rpcErr != nil {
		return SetSessionModeResponse{}, rpcErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess.mode = req.ModeID
	sess.updatedAt = time.Now().UTC()
	if err := s.saveSessionMeta(sess); err != nil {
		return SetSessionModeResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	return SetSessionModeResponse{}, nil
}

func (s *Server) handlePrompt(ctx context.Context, params jsontext.Value) (PromptResponse, *RPCError) {
	var req PromptRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("decode session/prompt params: %v", err))
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		return PromptResponse{}, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}

	sess, rpcErr := s.getOrLoadSession(ctx, sid)
	if rpcErr != nil {
		return PromptResponse{}, rpcErr
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	promptState := &activePrompt{runCancel: runCancel}

	s.mu.Lock()
	if sess.active != nil {
		s.mu.Unlock()
		return PromptResponse{}, newRPCError(ErrCodeInvalidRequest, fmt.Sprintf("session %q already has an active prompt", sid))
	}
	sess.active = promptState
	workspace := sess.cwd
	extraDirs := slices.Clone(sess.additionalDirectories)
	providerName := sess.providerName
	modelID := sess.modelID
	effort := sess.effort
	mode := sess.mode
	systemPrompt := sess.systemPrompt
	cat := s.sessionCatalog(sess)
	mcpMgr := sess.mcp
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if sess.active == promptState {
			sess.active = nil
		}
		s.mu.Unlock()
	}()

	attachDir := filepath.Join(s.storeDirectory, "operations", sid, "attachments")
	promptText, err := promptBlocksToText(req.Prompt, attachDir)
	if err != nil {
		var re *RPCError
		if errors.As(err, &re) {
			return PromptResponse{}, re
		}
		return PromptResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}

	if promptState.isCancelled() || ctx.Err() != nil {
		return PromptResponse{StopReason: StopReasonCancelled}, nil
	}

	getenv := layeredGetenv(workspace, s.opts.Getenv)
	if strings.TrimSpace(promptText) == "/status" {
		return s.handleStatusCommand(sid, workspace, providerName, modelID, effort, mode, cat, mcpMgr, getenv)
	}

	selected, err := providers.Find(s.opts.Providers, providerName)
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInvalidParams, err.Error())
	}
	configuredBaseURL := strings.TrimSpace(s.opts.BaseURL)
	if configuredBaseURL == "" {
		configuredBaseURL = strings.TrimSpace(getenv("UNREAL_HARNESS_LLM_BASE_URL"))
	}
	if configuredBaseURL == "" {
		configuredBaseURL = selected.BaseURL
	}
	apiKey, err := selected.APIKey(getenv)
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeAuthRequired, err.Error())
	}
	client, err := selected.NewClient(apiKey, configuredBaseURL, s.opts.MaxAttempts, getenv)
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeAuthRequired, fmt.Sprintf("create %s client: %v", selected.Name, err))
	}
	defer func() {
		_ = client.Close()
	}()

	store, err := localfile.New(s.storeDirectory)
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	restored, err := store.Resume(runCtx, session.ID(sid))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PromptResponse{}, newRPCError(ErrCodeResourceNotFound, fmt.Sprintf("session %q not found", sid))
		}
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("resume session %q: %v", sid, err))
	}

	operationDirectory := filepath.Join(s.storeDirectory, "operations", sid)
	if err := os.MkdirAll(operationDirectory, 0o700); err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("create operation directory: %v", err))
	}
	shell := strings.TrimSpace(getenv("SHELL"))
	if shell == "" {
		shell = "/bin/sh"
	}

	skills, skillErrors := discoverSessionSkills(workspace, getenv)
	for _, skillErr := range skillErrors {
		if s.conn != nil && s.conn.stderr != nil {
			_, _ = fmt.Fprintf(s.conn.stderr, "unreal-agent-runner acp: skill error: %v\n", skillErr)
		}
	}

	modelMeta := cat.settings.Model(selected.Name, modelID)
	selectedModel := llm.Model{
		ID:                  modelID,
		CompactionThreshold: modelMeta.CompactionThreshold,
	}
	if providerSupportsReasoning(selected.Name) {
		selectedModel.ReasoningEffort = effort
	}

	inputs, err := inbox.New(runCtx, restored.InputIDs)
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("open inbox: %v", err))
	}

	names := []string{tool.BashName, tool.ViewImageName}
	if len(skills) != 0 {
		names = append(names, tool.SkillUseName)
	}
	baseRegistry := tool.NewRegistry(tool.StaticTranslators{
		Bash: bash.New(bash.Config{
			Shell:         shell,
			Directory:     workspace,
			BaseDirectory: operationDirectory,
		}),
		ViewImage: viewimage.New(viewimage.Config{Directory: workspace}),
	}, names...)
	for _, skill := range skills {
		if _, err := baseRegistry.RegisterSkill(skill); err != nil {
			return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("register skill %q: %v", skill.Path, err))
		}
	}

	registry := baseRegistry
	var remoteJobs []operation.RemoteJobHandler
	var planWG sync.WaitGroup
	if s.opts.EnableDAG {
		dagDir := filepath.Join(operationDirectory, "dag")
		dagRuntime := dag.NewRuntime(runCtx, dag.RuntimeConfig{
			Workspace: workspace,
			StateDir:  dagDir,
			Shell:     shell,
			Inbox:     inputs,
			Executor: dag.MultiExecutor{
				Shell: dag.ShellExecutor{Shell: shell},
				Agent: dag.NewAgentExecutor(dag.AgentExecutorConfig{
					LLM:      client,
					Model:    selectedModel,
					Shell:    shell,
					StateDir: dagDir,
					Skills:   skills,
				}),
			},
		})
		dagUpdates, unsubDAG := dagRuntime.Subscribe()
		planWG.Go(func() {
			for snap := range dagUpdates {
				_ = s.conn.Notify("session/update", SessionNotification{
					SessionID: sid,
					Update:    dagSnapshotToPlanUpdate(snap),
				})
			}
		})
		defer func() {
			unsubDAG()
			planWG.Wait()
			dagRuntime.Close()
		}()
		remoteJobs = append(remoteJobs, dag.NewRemoteJobHandler(runCtx, dagRuntime))
		registry = dag.WrapRegistry(registry, dag.NewTranslator())
	}

	if mcpMgr != nil && mcpMgr.ToolCount() > 0 {
		remoteJobs = append(remoteJobs, mcpMgr.NewRemoteJobHandler(runCtx))
		registry = mcpMgr.WrapRegistry(registry)
	}

	bridge := newItemBridge(sid, func(n SessionNotification) error {
		return s.conn.Notify("session/update", n)
	}, registry, mcpMgr, modelMeta.ContextWindow, false)

	localOps := operation.NewLocalOperationManager(runCtx, remoteJobs...)
	var opManager operation.Manager = localOps
	if mode == modeAsk {
		opManager = newPermissionOperationManager(runCtx, sid, localOps, bridge, func(permCtx context.Context, permReq RequestPermissionRequest) (RequestPermissionResponse, error) {
			var permResp RequestPermissionResponse
			err := s.conn.Call(permCtx, "session/request_permission", permReq, &permResp)
			return permResp, err
		})
	}
	defer func() {
		runCancel()
		for range opManager.Updates() {
		}
	}()

	var settingsReasoning llm.ReasoningEffort
	if providerSupportsReasoning(selected.Name) {
		settingsReasoning = effort
	}
	settingsPayload, err := json.Marshal(inbox.ControlMessage{
		Mode: inbox.UpdateSettings,
		Parameters: inbox.Settings{
			Model:               modelID,
			CompactionThreshold: new(selectedModel.CompactionThreshold),
			ReasoningEffort:     settingsReasoning,
		},
	})
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("encode settings: %v", err))
	}
	if err := inputs.Submit(runCtx, inbox.Input{
		ID:      inbox.ID(uuid.New().String()),
		Kind:    inbox.InputControl,
		Payload: settingsPayload,
	}); err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("submit settings: %v", err))
	}

	promptPayload, err := json.Marshal(promptText)
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("encode prompt: %v", err))
	}
	if err := inputs.Submit(runCtx, inbox.Input{
		ID:      inbox.ID(uuid.New().String()),
		Kind:    inbox.InputExternal,
		Payload: promptPayload,
	}); err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("submit prompt: %v", err))
	}

	stopPayload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.StopWhenIdle})
	if err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("encode stop control: %v", err))
	}
	if err := inputs.Submit(runCtx, inbox.Input{
		ID:      inbox.ID(uuid.New().String()),
		Kind:    inbox.InputControl,
		Payload: stopPayload,
	}); err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("submit stop control: %v", err))
	}

	// Hook cancel controller after submitting initial items so StopHard lands cleanly.
	promptState.setInbox(inputs)

	builder := contextbuilder.NewBuilder(skills...)
	builder.SetModel(selectedModel)
	effectivePrompt := systemPrompt
	if len(extraDirs) > 0 {
		effectivePrompt += "\n\n## Additional Directories\n- " + strings.Join(extraDirs, "\n- ")
	}
	builder.SetSystemPrompt(effectivePrompt)
	for _, def := range registry.StaticDefinitions() {
		builder.AddTool(def.Tool)
	}

	observerID := store.AddObserver(bridge.Observe)
	defer store.RemoveObserver(observerID)

	llmAdapter := streamingAdapter{
		inner:            client,
		onDelta:          bridge.OnStreamDelta,
		isCompactionTurn: bridge.IsCompactionTurn,
	}

	coord := coordinator.New(coordinator.Dependencies{
		ToolHeartbeatInterval: s.opts.ToolHeartbeatInterval,
		SessionID:             session.ID(sid),
		Inbox:                 inputs,
		Restored:              restored,
		Sessions:              store,
		ContextBuilder:        builder,
		LLM:                   llmAdapter,
		Tools:                 registry,
		Operations:            opManager,
	})
	coordErr := coord.Run(runCtx)
	bridgeErr := bridge.Err()

	now := time.Now().UTC()
	var emittedTitle string
	s.mu.Lock()
	if sess.title == "" {
		sess.title = truncateOneLine(promptText, 80)
		emittedTitle = sess.title
	}
	sess.updatedAt = now
	_ = s.saveSessionMeta(sess)
	s.mu.Unlock()

	if emittedTitle != "" {
		updatedAt := now.Format(time.RFC3339)
		_ = s.conn.Notify("session/update", SessionNotification{
			SessionID: sid,
			Update: SessionInfoUpdate{
				SessionUpdate: "session_info_update",
				Title:         &emittedTitle,
				UpdatedAt:     &updatedAt,
			},
		})
	}

	usage := bridge.Usage()
	if promptState.isCancelled() || (ctx.Err() != nil && errors.Is(coordErr, context.Canceled)) {
		return PromptResponse{StopReason: StopReasonCancelled, Usage: usage}, nil
	}
	if bridgeErr != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, fmt.Sprintf("emit session update: %v", bridgeErr))
	}
	if coordErr != nil {
		return PromptResponse{}, classifyCoordinatorError(coordErr)
	}

	lastStop, lastFailure := bridge.FinalState()
	if lastFailure != nil && lastStop != llm.StopRefused {
		msg := lastFailure.Message
		if msg == "" {
			msg = "model response failed"
		}
		return PromptResponse{}, newRPCError(ErrCodeInternal, msg)
	}

	return PromptResponse{
		StopReason: mapStopReason(lastStop),
		Usage:      usage,
	}, nil
}

func (s *Server) handleStatusCommand(
	sid, workspace, providerName, modelID string,
	effort llm.ReasoningEffort,
	mode string,
	cat modelCatalog,
	mcpMgr *mcpSessionManager,
	getenv func(string) string,
) (PromptResponse, *RPCError) {
	skills, _ := discoverSessionSkills(workspace, getenv)
	tools := []string{tool.BashName, tool.ViewImageName}
	if len(skills) > 0 {
		tools = append(tools, fmt.Sprintf("%s (%d skills)", tool.SkillUseName, len(skills)))
	}
	if s.opts.EnableDAG {
		tools = append(tools, dag.ToolName)
	}
	mcpServers, mcpTools := 0, 0
	if mcpMgr != nil {
		mcpServers = mcpMgr.ServerCount()
		mcpTools = mcpMgr.ToolCount()
	}
	reasoningStr := "unsupported"
	if providerSupportsReasoning(providerName) {
		reasoningStr = string(effort)
	}
	text := fmt.Sprintf(
		"**Unreal Agent Status**\n- **Session**: `%s`\n- **Workspace**: `%s`\n- **Provider / Model**: `%s` (`%s`)\n- **Reasoning Effort**: `%s`\n- **Permission Mode**: `%s`\n- **Tools**: %s\n- **MCP Servers**: %d connected (%d tools)",
		sid,
		workspace,
		cat.formatValue(providerName, modelID),
		providerName,
		reasoningStr,
		mode,
		strings.Join(tools, ", "),
		mcpServers,
		mcpTools,
	)
	if err := s.conn.Notify("session/update", SessionNotification{
		SessionID: sid,
		Update: ContentChunkUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       ContentBlock{Type: "text", Text: text},
		},
	}); err != nil {
		return PromptResponse{}, newRPCError(ErrCodeInternal, err.Error())
	}
	return PromptResponse{StopReason: StopReasonEndTurn}, nil
}

func (s *Server) emitAvailableCommands(sessionID string) {
	_ = s.conn.Notify("session/update", SessionNotification{
		SessionID: sessionID,
		Update: AvailableCommandsUpdate{
			SessionUpdate: "available_commands_update",
			AvailableCommands: []AvailableCommand{
				{
					Name:        "status",
					Description: "Show active provider, model, reasoning effort, mode, and MCP tool status",
				},
			},
		},
	})
}

func classifyCoordinatorError(err error) *RPCError {
	var apiErr *responsesapi.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return newRPCError(ErrCodeAuthRequired, err.Error())
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "credentials rejected") || strings.Contains(lower, "unauthorized") {
		return newRPCError(ErrCodeAuthRequired, err.Error())
	}
	return newRPCError(ErrCodeInternal, err.Error())
}

func mapStopReason(stop llm.StopReason) StopReason {
	switch stop {
	case llm.StopMaxOutputTokens:
		return StopReasonMaxTokens
	case llm.StopRefused:
		return StopReasonRefusal
	default:
		return StopReasonEndTurn
	}
}

func (s *Server) cancelSession(sessionID string) {
	s.mu.Lock()
	sess := s.sessions[sessionID]
	var active *activePrompt
	if sess != nil {
		active = sess.active
	}
	s.mu.Unlock()
	if active != nil {
		active.triggerCancel()
	}
}

func (s *Server) attachExistingSession(
	ctx context.Context,
	sessionID string,
	rawCwd string,
	rawAdditionalDirs []string,
	rawMCPServers []jsontext.Value,
	sysPrompt *SystemPrompt,
) (*acpSession, *RPCError) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, newRPCError(ErrCodeInvalidParams, "sessionId must not be empty")
	}
	cwd, err := validateWorkspaceDir(rawCwd)
	if err != nil {
		return nil, newRPCError(ErrCodeInvalidParams, err.Error())
	}
	extraDirs, err := validateAdditionalDirs(rawAdditionalDirs)
	if err != nil {
		return nil, newRPCError(ErrCodeInvalidParams, err.Error())
	}

	sess, rpcErr := s.getOrLoadSession(ctx, sid)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if err := sess.mcp.Sync(ctx, cwd, rawMCPServers, s.conn.stderr); err != nil {
		var re *RPCError
		if errors.As(err, &re) {
			return nil, re
		}
		return nil, newRPCError(ErrCodeInvalidParams, err.Error())
	}

	cat := s.workspaceCatalog(cwd)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess.cwd = cwd
	sess.catalog = cat
	if len(extraDirs) > 0 || rawAdditionalDirs != nil {
		sess.additionalDirectories = extraDirs
	}
	if sysPrompt != nil {
		updatedPrompt, pErr := systemPromptFromRequest(sess.systemPrompt, sysPrompt)
		if pErr != nil {
			return nil, pErr
		}
		sess.systemPrompt = updatedPrompt
	}
	sess.updatedAt = time.Now().UTC()
	if err := s.saveSessionMeta(sess); err != nil {
		return nil, newRPCError(ErrCodeInternal, err.Error())
	}
	return sess, nil
}

func (s *Server) getOrLoadSession(ctx context.Context, sessionID string) (*acpSession, *RPCError) {
	s.mu.Lock()
	if existing, ok := s.sessions[sessionID]; ok {
		s.mu.Unlock()
		return existing, nil
	}
	s.mu.Unlock()

	store, err := localfile.New(s.storeDirectory)
	if err != nil {
		return nil, newRPCError(ErrCodeInternal, err.Error())
	}
	snapshot, err := store.Inspect(ctx, session.ID(sessionID))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, newRPCError(ErrCodeResourceNotFound, fmt.Sprintf("session %q not found", sessionID))
		}
		return nil, newRPCError(ErrCodeInvalidParams, fmt.Sprintf("inspect session %q: %v", sessionID, err))
	}

	sess := &acpSession{
		id:           sessionID,
		providerName: s.catalog.defaultProvider,
		modelID:      s.catalog.defaultModelID,
		effort:       s.catalog.defaultEffort,
		mode:         s.opts.PermissionMode,
		systemPrompt: defaultSystemPrompt,
		updatedAt:    snapshot.Session.CreatedAt,
		catalog:      s.catalog,
		mcp:          newMCPSessionManager(),
	}
	if meta, err := s.readSessionMeta(sessionID); err == nil {
		sess.cwd = meta.Cwd
		sess.additionalDirectories = meta.AdditionalDirectories
		sess.title = meta.Title
		if meta.Provider != "" {
			sess.providerName = meta.Provider
		}
		if meta.Model != "" {
			sess.modelID = meta.Model
		}
		if meta.Effort.Valid() {
			sess.effort = meta.Effort
		}
		if validPermissionMode(meta.Mode) {
			sess.mode = meta.Mode
		}
		if meta.SystemPrompt != "" {
			sess.systemPrompt = meta.SystemPrompt
		}
		if parsedTime, parseErr := time.Parse(time.RFC3339, meta.UpdatedAt); parseErr == nil {
			sess.updatedAt = parsedTime
		}
		if meta.Cwd != "" {
			sess.catalog = s.workspaceCatalog(meta.Cwd)
		}
	}

	s.mu.Lock()
	if existing, ok := s.sessions[sessionID]; ok {
		s.mu.Unlock()
		_ = sess.mcp.Close()
		return existing, nil
	}
	s.sessions[sessionID] = sess
	s.mu.Unlock()
	return sess, nil
}

func (s *Server) replaySessionHistory(ctx context.Context, sess *acpSession) error {
	store, err := localfile.New(s.storeDirectory)
	if err != nil {
		return err
	}
	operationDirectory := filepath.Join(s.storeDirectory, "operations", sess.id)
	shell := "/bin/sh"
	if s.opts.Getenv != nil {
		if envShell := strings.TrimSpace(s.opts.Getenv("SHELL")); envShell != "" {
			shell = envShell
		}
	}
	baseRegistry := tool.NewRegistry(tool.StaticTranslators{
		Bash: bash.New(bash.Config{
			Shell:         shell,
			Directory:     sess.cwd,
			BaseDirectory: operationDirectory,
		}),
		ViewImage: viewimage.New(viewimage.Config{Directory: sess.cwd}),
	}, tool.BashName, tool.ViewImageName, tool.SkillUseName)
	registry := baseRegistry
	if s.opts.EnableDAG {
		registry = dag.WrapRegistry(registry, dag.NewTranslator())
	}
	if sess.mcp != nil && sess.mcp.ToolCount() > 0 {
		registry = sess.mcp.WrapRegistry(registry)
	}

	bridge := newItemBridge(sess.id, func(n SessionNotification) error {
		return s.conn.Notify("session/update", n)
	}, registry, sess.mcp, 0, true)

	after := sessionstore.BeforeFirst
	for {
		page, err := store.Items(ctx, session.ID(sess.id), after, replayHistoryLimit)
		if err != nil {
			return err
		}
		for _, item := range page.Items {
			bridge.Observe(session.ID(sess.id), item)
			if err := bridge.Err(); err != nil {
				return err
			}
		}
		if !page.More {
			break
		}
		after = page.NextAfter
	}
	return nil
}

func lastSessionTurnID(ctx context.Context, store sessionstore.Store, sid session.ID) (session.TurnID, error) {
	after := sessionstore.BeforeFirst
	var last session.TurnID
	for {
		page, err := store.Items(ctx, sid, after, replayHistoryLimit)
		if err != nil {
			return "", err
		}
		for _, item := range page.Items {
			if turn, ok := item.Data.(session.Turn); ok {
				last = turn.ID
			}
		}
		if !page.More {
			return last, nil
		}
		after = page.NextAfter
	}
}

func (s *Server) metaPath(sessionID string) string {
	return filepath.Join(s.storeDirectory, sessionID+sessionMetaSuffix)
}

func (s *Server) readSessionMeta(sessionID string) (sessionMeta, error) {
	data, err := os.ReadFile(s.metaPath(sessionID))
	if err != nil {
		return sessionMeta{}, err
	}
	var meta sessionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return sessionMeta{}, err
	}
	return meta, nil
}

func (s *Server) saveSessionMeta(sess *acpSession) error {
	meta := sessionMeta{
		Cwd:                   sess.cwd,
		AdditionalDirectories: sess.additionalDirectories,
		Title:                 sess.title,
		Provider:              sess.providerName,
		Model:                 sess.modelID,
		Effort:                sess.effort,
		Mode:                  sess.mode,
		SystemPrompt:          sess.systemPrompt,
		UpdatedAt:             sess.updatedAt.UTC().Format(time.RFC3339),
	}
	encoded, err := json.Marshal(meta, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("encode session metadata: %w", err)
	}
	target := s.metaPath(sess.id)
	tmp, err := os.CreateTemp(s.storeDirectory, ".acp-meta-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp session metadata: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(append(encoded, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write session metadata: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close session metadata: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("save session metadata: %w", err)
	}
	tmpPath = ""
	return nil
}

func validateWorkspaceDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("cwd %q must be an absolute directory path", raw)
	}
	cleaned := filepath.Clean(trimmed)
	info, err := os.Stat(cleaned)
	if err != nil {
		return "", fmt.Errorf("inspect cwd %q: %w", cleaned, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q is not a directory", cleaned)
	}
	return cleaned, nil
}

func validateAdditionalDirs(dirs []string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(dirs))
	for i, d := range dirs {
		validated, err := validateWorkspaceDir(d)
		if err != nil {
			return nil, fmt.Errorf("additionalDirectories[%d]: %w", i, err)
		}
		out = append(out, validated)
	}
	return out, nil
}
