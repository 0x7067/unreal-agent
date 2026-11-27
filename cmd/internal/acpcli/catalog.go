package acpcli

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/providers"
	"github.com/unreallabsai/unreal-agent/cmd/internal/xdgpath"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/settings"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

const (
	configIDModel        = "model"
	configIDThoughtLevel = "thought_level"
	configIDMode         = "mode"

	modeFullAccess = "full"
	modeAsk        = "ask"

	defaultCodexModel = "gpt-6.1-sol"
)

var providerPriorityOrder = []string{
	"openai-codex",
	"openai",
	"anthropic",
	"opencode-go",
	"openrouter",
	"fireworks",
	"home-llama",
	"ollama",
}

type savedPreferences struct {
	Provider        string              `json:"provider"`
	Model           string              `json:"model"`
	ReasoningEffort llm.ReasoningEffort `json:"reasoning_effort"`
}

type catalogEntry struct {
	value           string // Exposed ACP value (`<model>` when pinned, `<provider>/<model>` when multi-provider).
	providerName    string
	modelID         string
	displayName     string
	description     string
	contextWindow   int64
	compactionLimit int64
}

type modelCatalog struct {
	availableProviders []providers.Provider
	pinnedProvider     string
	settings           settings.Settings
	preferences        savedPreferences
	entries            []catalogEntry
	defaultProvider    string
	defaultModelID     string
	defaultEffort      llm.ReasoningEffort
}

func loadCatalog(
	available []providers.Provider,
	pinnedProvider string,
	explicitModel string,
	explicitEffort string,
	getenv func(string) string,
) (modelCatalog, error) {
	if len(available) == 0 {
		available = providers.Default()
	}
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	pinnedProvider = strings.ToLower(strings.TrimSpace(pinnedProvider))
	if pinnedProvider != "" {
		if _, err := providers.Find(available, pinnedProvider); err != nil {
			return modelCatalog{}, err
		}
	}

	var configured settings.Settings
	var prefs savedPreferences
	if configDir, err := xdgpath.ConfigDirectory(getenv); err == nil {
		if loaded, err := settings.Load(filepath.Join(configDir, "settings.json")); err == nil {
			configured = loaded
		}
		prefs = readSavedPreferences(filepath.Join(configDir, "preferences.json"))
	} else {
		// Fall back to embedded defaults when config directory cannot be resolved.
		if loaded, err := settings.Load(filepath.Join(os.DevNull, "settings.json")); err == nil {
			configured = loaded
		}
	}

	activeProviders := selectCatalogProviders(available, pinnedProvider, configured, getenv)
	entries := buildCatalogEntries(activeProviders, pinnedProvider, configured)

	// Ensure an explicit model flag/env is always present in the catalog.
	defaultProvider, defaultModelID := resolveDefaultModel(
		available, activeProviders, pinnedProvider, strings.TrimSpace(explicitModel), prefs, configured, getenv,
	)
	if !hasCatalogModel(entries, defaultProvider, defaultModelID) {
		entries = append([]catalogEntry{makeCatalogEntry(pinnedProvider, defaultProvider, defaultModelID, configured)}, entries...)
	}

	defaultEffort := llm.ReasoningEffortHigh
	if strings.TrimSpace(explicitEffort) != "" {
		parsed, err := parseReasoningEffort(explicitEffort)
		if err != nil {
			return modelCatalog{}, err
		}
		defaultEffort = parsed
	} else if prefs.ReasoningEffort.Valid() {
		defaultEffort = prefs.ReasoningEffort
	}

	return modelCatalog{
		availableProviders: available,
		pinnedProvider:     pinnedProvider,
		settings:           configured,
		preferences:        prefs,
		entries:            entries,
		defaultProvider:    defaultProvider,
		defaultModelID:     defaultModelID,
		defaultEffort:      defaultEffort,
	}, nil
}

func readSavedPreferences(path string) savedPreferences {
	data, err := os.ReadFile(path)
	if err != nil {
		return savedPreferences{}
	}
	var prefs savedPreferences
	if err := json.Unmarshal(data, &prefs); err != nil {
		return savedPreferences{}
	}
	return prefs
}

func selectCatalogProviders(
	available []providers.Provider,
	pinnedProvider string,
	configured settings.Settings,
	getenv func(string) string,
) []providers.Provider {
	if pinnedProvider != "" {
		p, err := providers.Find(available, pinnedProvider)
		if err != nil {
			return nil
		}
		return []providers.Provider{p}
	}

	ordered := orderProviders(available)
	var credentialed []providers.Provider
	for _, p := range ordered {
		if providerLocallyConfigured(p, configured, getenv) {
			credentialed = append(credentialed, p)
		}
	}
	if len(credentialed) > 0 {
		return credentialed
	}
	// If no credentials exist yet on the host, still expose known models so
	// clients/pickers can list them before auth errors are surfaced on prompt.
	return ordered
}

func orderProviders(available []providers.Provider) []providers.Provider {
	byName := make(map[string]providers.Provider, len(available))
	for _, p := range available {
		byName[p.Name] = p
	}
	ordered := make([]providers.Provider, 0, len(available))
	seen := make(map[string]bool, len(available))
	for _, name := range providerPriorityOrder {
		if p, ok := byName[name]; ok {
			ordered = append(ordered, p)
			seen[name] = true
		}
	}
	for _, p := range available {
		if !seen[p.Name] {
			ordered = append(ordered, p)
		}
	}
	return ordered
}

func providerLocallyConfigured(p providers.Provider, configured settings.Settings, getenv func(string) string) bool {
	switch p.Name {
	case "openai-codex":
		client, err := p.NewClient("", p.BaseURL, 1, getenv)
		if err != nil {
			return false
		}
		_ = client.Close()
		return true
	case "ollama":
		if strings.TrimSpace(getenv("OLLAMA_HOST")) != "" {
			return true
		}
		return len(configured.Providers["ollama"].Models) > 0
	default:
		_, err := p.APIKey(getenv)
		return err == nil
	}
}

func buildCatalogEntries(activeProviders []providers.Provider, pinnedProvider string, configured settings.Settings) []catalogEntry {
	var entries []catalogEntry
	for _, p := range activeProviders {
		models := configured.Providers[p.Name].Models
		seen := make(map[string]bool, len(models)+1)
		if p.Name == "openai-codex" {
			// TUI prefers defaultCodexModel (gpt-6.1-sol) if present; include it first if in catalog.
			if idx := slices.IndexFunc(models, func(m settings.Model) bool { return m.ID == defaultCodexModel }); idx > 0 {
				reordered := make([]settings.Model, 0, len(models))
				reordered = append(reordered, models[idx])
				reordered = append(reordered, models[:idx]...)
				reordered = append(reordered, models[idx+1:]...)
				models = reordered
			}
		}
		for _, m := range models {
			seen[m.ID] = true
			entries = append(entries, makeCatalogEntryFromSettings(pinnedProvider, p.Name, configured.Providers[p.Name].Info.Name, m))
		}
		defaultID := providerDefaultModel(p, configured)
		if defaultID != "" && !seen[defaultID] {
			entries = append(entries, makeCatalogEntry(pinnedProvider, p.Name, defaultID, configured))
		}
	}
	return entries
}

func makeCatalogEntryFromSettings(pinnedProvider, providerName, providerDisplay string, m settings.Model) catalogEntry {
	if providerDisplay == "" {
		providerDisplay = providerTitle(providerName)
	}
	value := m.ID
	if pinnedProvider == "" {
		value = providerName + "/" + m.ID
	}
	name := m.Name
	if name == "" {
		name = m.ID
	}
	desc := providerDisplay
	if m.ContextWindow > 0 {
		desc = fmt.Sprintf("%s · %dk context", providerDisplay, m.ContextWindow/1000)
	}
	return catalogEntry{
		value:           value,
		providerName:    providerName,
		modelID:         m.ID,
		displayName:     name,
		description:     desc,
		contextWindow:   m.ContextWindow,
		compactionLimit: m.CompactionThreshold,
	}
}

func makeCatalogEntry(pinnedProvider, providerName, modelID string, configured settings.Settings) catalogEntry {
	if model := configured.Model(providerName, modelID); model.ID != "" {
		return makeCatalogEntryFromSettings(pinnedProvider, providerName, configured.Providers[providerName].Info.Name, model)
	}
	value := modelID
	if pinnedProvider == "" {
		value = providerName + "/" + modelID
	}
	return catalogEntry{
		value:        value,
		providerName: providerName,
		modelID:      modelID,
		displayName:  modelID,
		description:  providerTitle(providerName),
	}
}

func providerTitle(name string) string {
	switch name {
	case "openai-codex":
		return "OpenAI Codex"
	case "openai":
		return "OpenAI"
	case "anthropic":
		return "Anthropic"
	case "opencode-go":
		return "OpenCode Go"
	case "openrouter":
		return "OpenRouter"
	case "fireworks":
		return "Fireworks"
	case "home-llama":
		return "Home Llama"
	case "ollama":
		return "Ollama"
	default:
		return name
	}
}

func providerDefaultModel(p providers.Provider, configured settings.Settings) string {
	if p.Name == "openai-codex" {
		return defaultCodexModel
	}
	if p.DefaultModel != "" {
		return p.DefaultModel
	}
	if models := configured.Providers[p.Name].Models; len(models) > 0 {
		return models[0].ID
	}
	return ""
}

func resolveDefaultModel(
	available []providers.Provider,
	active []providers.Provider,
	pinnedProvider string,
	explicitModel string,
	prefs savedPreferences,
	configured settings.Settings,
	getenv func(string) string,
) (string, string) {
	if explicitModel != "" {
		pName, mID, err := resolveModelSelection(explicitModel, pinnedProvider, pinnedProvider, available)
		if err == nil {
			return pName, mID
		}
		if pinnedProvider != "" {
			return pinnedProvider, explicitModel
		}
		return "openai", explicitModel
	}

	if pinnedProvider == "" && prefs.Provider != "" && prefs.Model != "" {
		if p, err := providers.Find(available, prefs.Provider); err == nil && providerLocallyConfigured(p, configured, getenv) {
			return prefs.Provider, prefs.Model
		}
	}

	for _, p := range active {
		if mID := providerDefaultModel(p, configured); mID != "" {
			return p.Name, mID
		}
	}
	return "openai", "gpt-6-astra"
}

func hasCatalogModel(entries []catalogEntry, providerName, modelID string) bool {
	for _, entry := range entries {
		if entry.providerName == providerName && entry.modelID == modelID {
			return true
		}
	}
	return false
}

// resolveModelSelection parses an ACP model ID (`<provider>/<model>` or bare `<model>`).
func resolveModelSelection(
	value string,
	currentProvider string,
	pinnedProvider string,
	available []providers.Provider,
) (providerName, modelID string, err error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", "", newRPCError(ErrCodeInvalidParams, "model must not be empty")
	}

	if pinnedProvider != "" {
		if strings.HasPrefix(trimmed, pinnedProvider+"/") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, pinnedProvider+"/"))
			if rest == "" {
				return "", "", newRPCError(ErrCodeInvalidParams, "model ID after provider prefix must not be empty")
			}
			return pinnedProvider, rest, nil
		}
		// Reject explicitly switching to a different known provider when pinned.
		if prefix, _, hasSlash := strings.Cut(trimmed, "/"); hasSlash {
			if _, findErr := providers.Find(available, prefix); findErr == nil && prefix != pinnedProvider {
				return "", "", newRPCError(ErrCodeInvalidParams, fmt.Sprintf("provider is pinned to %q; cannot select %q", pinnedProvider, trimmed))
			}
		}
		return pinnedProvider, trimmed, nil
	}

	if prefix, rest, hasSlash := strings.Cut(trimmed, "/"); hasSlash {
		if _, findErr := providers.Find(available, prefix); findErr == nil {
			rest = strings.TrimSpace(rest)
			if rest == "" {
				return "", "", newRPCError(ErrCodeInvalidParams, fmt.Sprintf("missing model ID after provider %q", prefix))
			}
			return prefix, rest, nil
		}
	}

	if currentProvider != "" {
		return currentProvider, trimmed, nil
	}
	return "openai", trimmed, nil
}

func providerSupportsReasoning(providerName string) bool {
	return providerName != "home-llama"
}

func parseReasoningEffort(value string) (llm.ReasoningEffort, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "low":
		return llm.ReasoningEffortLow, nil
	case "medium":
		return llm.ReasoningEffortMedium, nil
	case "high":
		return llm.ReasoningEffortHigh, nil
	case "xhigh":
		return llm.ReasoningEffortXHigh, nil
	case "max":
		return llm.ReasoningEffortMax, nil
	default:
		return "", fmt.Errorf("thinking_level must be one of: low, medium, high, xhigh, max")
	}
}

func validPermissionMode(mode string) bool {
	return mode == modeFullAccess || mode == modeAsk
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (c modelCatalog) formatValue(providerName, modelID string) string {
	if c.pinnedProvider != "" {
		return modelID
	}
	return providerName + "/" + modelID
}

func (c modelCatalog) lookup(providerName, modelID string) catalogEntry {
	for _, entry := range c.entries {
		if entry.providerName == providerName && entry.modelID == modelID {
			return entry
		}
	}
	return makeCatalogEntry(c.pinnedProvider, providerName, modelID, c.settings)
}

func (c modelCatalog) buildConfigOptions(providerName, modelID string, effort llm.ReasoningEffort, mode string) []SessionConfigOption {
	currentModelValue := c.formatValue(providerName, modelID)
	modelOptions := make([]SessionConfigSelectOption, 0, len(c.entries)+1)
	seenCurrent := false
	for _, entry := range c.entries {
		if entry.value == currentModelValue {
			seenCurrent = true
		}
		modelOptions = append(modelOptions, SessionConfigSelectOption{
			Value:       entry.value,
			Name:        entry.displayName,
			Description: strPtr(entry.description),
		})
	}
	if !seenCurrent {
		custom := c.lookup(providerName, modelID)
		modelOptions = append([]SessionConfigSelectOption{{
			Value:       custom.value,
			Name:        custom.displayName,
			Description: strPtr(custom.description),
		}}, modelOptions...)
	}

	opts := []SessionConfigOption{
		{
			ID:           configIDModel,
			Name:         "Model",
			Description:  strPtr("Select provider and model"),
			Category:     strPtr(configIDModel),
			Type:         "select",
			CurrentValue: currentModelValue,
			Options:      modelOptions,
		},
	}

	if providerSupportsReasoning(providerName) {
		if !effort.Valid() {
			effort = llm.ReasoningEffortHigh
		}
		opts = append(opts, SessionConfigOption{
			ID:           configIDThoughtLevel,
			Name:         "Reasoning Effort",
			Description:  strPtr("Controls reasoning budget/effort for supported models"),
			Category:     strPtr(configIDThoughtLevel),
			Type:         "select",
			CurrentValue: string(effort),
			Options: []SessionConfigSelectOption{
				{Value: "low", Name: "Low", Description: strPtr("Fast responses with minimal reasoning")},
				{Value: "medium", Name: "Medium", Description: strPtr("Balanced speed and reasoning depth")},
				{Value: "high", Name: "High", Description: strPtr("Thorough reasoning (default)")},
				{Value: "xhigh", Name: "Extra High", Description: strPtr("Maximum reasoning effort on supported models")},
				{Value: "max", Name: "Max", Description: strPtr("Highest reasoning budget")},
			},
		})
	}

	opts = append(opts, SessionConfigOption{
		ID:           configIDMode,
		Name:         "Mode",
		Description:  strPtr("Controls tool execution approvals"),
		Category:     strPtr(configIDMode),
		Type:         "select",
		CurrentValue: mode,
		Options: []SessionConfigSelectOption{
			{Value: modeFullAccess, Name: "Full Access", Description: strPtr("Run workspace tools without interactive approval prompts")},
			{Value: modeAsk, Name: "Ask", Description: strPtr("Request permission before executing shell commands")},
		},
	})

	return opts
}

func (c modelCatalog) buildModelState(providerName, modelID string) *SessionModelState {
	currentModelValue := c.formatValue(providerName, modelID)
	models := make([]ModelInfo, 0, len(c.entries)+1)
	seenCurrent := false
	for _, entry := range c.entries {
		if entry.value == currentModelValue {
			seenCurrent = true
		}
		models = append(models, ModelInfo{
			ModelID:     entry.value,
			Name:        entry.displayName,
			Description: strPtr(entry.description),
		})
	}
	if !seenCurrent {
		custom := c.lookup(providerName, modelID)
		models = append([]ModelInfo{{
			ModelID:     custom.value,
			Name:        custom.displayName,
			Description: strPtr(custom.description),
		}}, models...)
	}
	return &SessionModelState{
		CurrentModelID:  currentModelValue,
		AvailableModels: models,
	}
}

func buildModeState(mode string) *SessionModeState {
	return &SessionModeState{
		CurrentModeID: mode,
		AvailableModes: []SessionMode{
			{ID: modeFullAccess, Name: "Full Access", Description: strPtr("Run workspace tools without interactive approval prompts")},
			{ID: modeAsk, Name: "Ask", Description: strPtr("Request permission before executing shell commands")},
		},
	}
}

// layeredGetenv merges <cwd>/.env under baseGetenv without mutating process env.
// Existing base environment variables take precedence, except SANDBOX_EGRESS_PROXY
// sets HTTPS_PROXY matching agentrunner.loadDotEnv semantics.
func layeredGetenv(cwd string, baseGetenv func(string) string) func(string) string {
	if baseGetenv == nil {
		baseGetenv = func(string) string { return "" }
	}
	dotEnv := readDotEnvMap(filepath.Join(cwd, ".env"))
	proxy := baseGetenv("SANDBOX_EGRESS_PROXY")
	if len(dotEnv) == 0 && proxy == "" {
		return baseGetenv
	}
	return func(key string) string {
		if key == "HTTPS_PROXY" && proxy != "" {
			return proxy
		}
		if val := baseGetenv(key); val != "" {
			return val
		}
		return dotEnv[key]
	}
}

func readDotEnvMap(path string) map[string]string {
	encoded, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return nil
	}
	values := make(map[string]string)
	for line := range strings.Lines(string(encoded)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, exists := strings.Cut(line, "=")
		if !exists {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		values[name] = strings.TrimSpace(value)
	}
	return values
}

// discoverSessionSkills scans project and user skill directories in priority
// order, deduplicating by skill name so higher-precedence roots win.
func discoverSessionSkills(workspace string, getenv func(string) string) ([]tool.Skill, []error) {
	roots := []string{
		filepath.Join(workspace, ".harness", "skills"),
		filepath.Join(workspace, ".agents", "skills"),
		filepath.Join(workspace, ".claude", "skills"),
	}
	home := ""
	if getenv != nil {
		home = strings.TrimSpace(getenv("HOME"))
	}
	if home == "" {
		if userHome, err := os.UserHomeDir(); err == nil {
			home = userHome
		}
	}
	if home != "" {
		roots = append(roots,
			filepath.Join(home, ".harness", "skills"),
			filepath.Join(home, ".agents", "skills"),
		)
	}

	var skills []tool.Skill
	var errs []error
	seen := make(map[string]struct{})
	for _, root := range roots {
		found, findErrs := tool.DiscoverSkills(root)
		errs = append(errs, findErrs...)
		for _, skill := range found {
			if _, dup := seen[skill.Name]; dup {
				continue
			}
			seen[skill.Name] = struct{}{}
			skills = append(skills, skill)
		}
	}
	return skills, errs
}
