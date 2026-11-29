package app

import (
	"context"

	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/session"
	"ori/internal/skills"
	"ori/internal/tool"
	"ori/internal/tool/mcp"
)

const (
	// UIRequestMCP asks a capable client to open the MCP management panel.
	UIRequestMCP = "mcp"
	// UIRequestSkills asks a capable client to open the skill management panel.
	UIRequestSkills = "skills"
	// UIRequestConfig asks a capable client to open the config management panel.
	UIRequestConfig = "config"
	// UIRequestSessions asks a capable client to open the session picker panel.
	UIRequestSessions = "sessions"
)

// ManagementService owns user-facing management operations for TUI panels and
// slash-command text fallbacks.
type ManagementService struct {
	cfg             *config.Config
	configPath      string
	mcpPath         string
	skillLoader     *skills.SkillLoader
	sessionStore    session.SessionStore
	mcpManager      *mcp.MCPManager
	toolRegistry    tool.Registry
	configMu        sync.Mutex
	prepareHotApply func(config.AgentDefaults) (func(), error)
}

// ManagementOptions configures a ManagementService.
type ManagementOptions struct {
	Config       *config.Config
	ConfigPath   string
	MCPPath      string
	SkillLoader  *skills.SkillLoader
	SessionStore session.SessionStore
	MCPManager   *mcp.MCPManager
	ToolRegistry tool.Registry
	// PrepareHotApply validates a candidate and returns the action to run after a successful save.
	PrepareHotApply func(config.AgentDefaults) (func(), error)
}

// MCPServerView is a stable TUI-friendly server snapshot.
type MCPServerView struct {
	Name      string
	Enabled   bool
	Connected bool
	Lifecycle string
	Tools     int
	Resources int
	Prompts   int
	LastError string
}

// SkillView is a stable TUI-friendly skill snapshot.
type SkillView struct {
	Name        string
	Description string
	Source      string
	Available   bool
	Enabled     bool
}

// ConfigFieldView describes one editable config field.
type ConfigFieldView struct {
	Key             string
	Label           string
	Value           string
	Kind            string
	RestartRequired bool
}

// SessionView is a stable TUI-friendly session snapshot.
type SessionView struct {
	Key                string
	Current            bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
	MessageCount       int
	LastMessagePreview string
}

// SessionToolCallView is a TUI-friendly persisted assistant tool call.
type SessionToolCallView struct {
	ID        string
	Name      string
	Arguments map[string]any
}

// SessionMessageView is a TUI-friendly persisted transcript message.
type SessionMessageView struct {
	Timestamp, CompletedAt time.Time
	StopReason             llm.StopReason
	IsError                bool
	Role                   string
	Content                string
	Reasoning              string
	Name                   string
	ToolCallID             string
	ToolCalls              []SessionToolCallView
}

// NewManagementService creates a management service with default user paths.
func NewManagementService(opts ManagementOptions) *ManagementService {
	cfg := opts.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	configPath := opts.ConfigPath
	if configPath == "" {
		configPath = cfg.SourcePath
	}
	home, _ := os.UserHomeDir()
	if configPath == "" && home != "" {
		configPath = config.DefaultConfigPath(home)
	}
	mcpPath := opts.MCPPath
	if mcpPath == "" && home != "" {
		mcpPath = config.DefaultMCPConfigPath(home)
	}
	s := &ManagementService{
		cfg:             cfg,
		configPath:      configPath,
		mcpPath:         mcpPath,
		skillLoader:     opts.SkillLoader,
		sessionStore:    opts.SessionStore,
		mcpManager:      opts.MCPManager,
		toolRegistry:    opts.ToolRegistry,
		prepareHotApply: opts.PrepareHotApply,
	}
	if s.mcpManager != nil && s.toolRegistry != nil {
		s.mcpManager.SetMetadataChangeHook(s.refreshMCPDirectTools)
	}
	return s
}

// Sessions returns persisted conversation sessions for management surfaces.
func (s *ManagementService) Sessions(currentKey string) []SessionView {
	if s == nil || s.sessionStore == nil {
		return nil
	}
	return sessionViews(s.sessionStore.List(), currentKey)
}

// SessionMessages returns the full persisted transcript for a session.
func (s *ManagementService) SessionMessages(key string) []SessionMessageView {
	if s == nil || s.sessionStore == nil || key == "" {
		return nil
	}
	sess, err := s.sessionStore.GetOrCreate(key)
	if err != nil {
		slog.Warn("could not read session history", "key", key, "error", err)
		return nil
	}
	return sessionMessageViews(sess.Messages)
}

func sessionViews(infos []session.SessionInfo, currentKey string) []SessionView {
	out := make([]SessionView, 0, len(infos))
	for _, info := range infos {
		out = append(out, SessionView{
			Key:                info.Key,
			Current:            info.Key == currentKey,
			CreatedAt:          info.CreatedAt,
			UpdatedAt:          info.UpdatedAt,
			MessageCount:       info.MessageCount,
			LastMessagePreview: info.LastMessagePreview,
		})
	}
	return out
}

func sessionMessageViews(messages []session.Message) []SessionMessageView {
	out := make([]SessionMessageView, 0, len(messages))
	for _, msg := range messages {
		content, reasoning := assistantDisplayContent(msg.Content)
		view := SessionMessageView{
			Timestamp: msg.Timestamp, CompletedAt: msg.CompletedAt, StopReason: llm.StopReason(msg.StopReason), IsError: msg.IsError,
			Role:       msg.Role,
			Content:    content,
			Reasoning:  reasoning,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
		}
		for _, tc := range msg.ToolCalls {
			view.ToolCalls = append(view.ToolCalls, SessionToolCallView{
				ID:        tc.ID,
				Name:      tc.Name,
				Arguments: tc.Arguments,
			})
		}
		out = append(out, view)
	}
	return out
}

// MCPServers returns the configured MCP servers.
func (s *ManagementService) MCPServers() []MCPServerView {
	if s == nil || s.mcpManager == nil {
		return nil
	}
	status := s.mcpManager.Status()
	out := make([]MCPServerView, 0, len(status))
	for _, item := range status {
		out = append(out, MCPServerView{
			Name:      item.Name,
			Enabled:   item.Enabled,
			Connected: item.Connected,
			Lifecycle: item.Lifecycle,
			Tools:     item.Tools,
			Resources: item.Resources,
			Prompts:   item.Prompts,
			LastError: item.LastError,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ToggleMCPServer persists and applies a server enabled toggle.
func (s *ManagementService) ToggleMCPServer(ctx context.Context, name string) (bool, error) {
	if s == nil || s.mcpManager == nil {
		return false, fmt.Errorf("MCP manager is not available")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	var current *MCPServerView
	for _, item := range s.MCPServers() {
		if item.Name == name {
			copy := item
			current = &copy
			break
		}
	}
	if current == nil {
		return false, fmt.Errorf("MCP server not found: %s", name)
	}
	next := !current.Enabled
	if s.mcpPath != "" {
		if err := config.PatchMCPServerEnabled(s.mcpPath, name, next); err != nil {
			return false, err
		}
	}
	defer s.refreshMCPDirectTools()
	if err := s.mcpManager.SetServerEnabled(ctx, name, next); err != nil {
		return false, err
	}

	return next, nil
}

// RefreshMCPServer connects a server and refreshes metadata.
func (s *ManagementService) RefreshMCPServer(ctx context.Context, name string) error {
	if s == nil || s.mcpManager == nil {
		return fmt.Errorf("MCP manager is not available")
	}
	if err := s.mcpManager.ConnectServer(ctx, name); err != nil {
		return err
	}
	s.refreshMCPDirectTools()
	return nil
}

func (s *ManagementService) refreshMCPDirectTools() {
	refreshMCPDirectTools(s.toolRegistry, s.mcpManager)
}

func refreshMCPDirectTools(reg tool.Registry, manager *mcp.MCPManager) {
	if reg == nil || manager == nil {
		return
	}
	for _, t := range reg.All() {
		if mcp.IsMCPDirectTool(t) {
			reg.Unregister(t.Name())
		}
	}
	for _, t := range manager.DirectTools() {
		reg.Register(t)
	}
}

// Skills returns all discoverable skills, including disabled ones.
func (s *ManagementService) Skills() []SkillView {
	if s == nil || s.skillLoader == nil {
		return nil
	}
	items := s.skillLoader.ListAllSkills(false)
	out := make([]SkillView, 0, len(items))
	for _, item := range items {
		out = append(out, SkillView{
			Name:        item.Name,
			Description: item.Description,
			Source:      item.Source,
			Available:   item.Available,
			Enabled:     item.Enabled,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ToggleSkill persists and applies a skill visibility toggle.
func (s *ManagementService) ToggleSkill(name string) (bool, error) {
	if s == nil || s.skillLoader == nil {
		return false, fmt.Errorf("skill loader is not available")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	disabled := map[string]bool{}
	for _, item := range s.cfg.Skills.Disabled {
		disabled[item] = true
	}
	if disabled[name] {
		delete(disabled, name)
	} else {
		disabled[name] = true
	}
	next := make([]string, 0, len(disabled))
	for item := range disabled {
		next = append(next, item)
	}
	sort.Strings(next)
	apply, err := s.prepareSettings(s.cfg.Agents)
	if err != nil {
		return false, err
	}
	if s.configPath != "" {
		if err := config.PatchConfigFile(s.configPath, map[string]any{
			"skills": map[string]any{"disabled": next},
		}); err != nil {
			return false, err
		}
	}
	s.cfg.Skills.Disabled = next
	s.skillLoader.SetDisabled(next)
	if apply != nil {
		apply()
	}
	return !disabled[name], nil
}

// ConfigFields returns editable common config fields.
func (s *ManagementService) ConfigFields() []ConfigFieldView {
	if s == nil || s.cfg == nil {
		return nil
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return configFields(s.cfg)
}

func configFields(cfg *config.Config) []ConfigFieldView {
	return []ConfigFieldView{
		{Key: "agents.provider", Label: "Provider", Value: cfg.Agents.Provider, Kind: "string"},
		{Key: "agents.api", Label: "Protocol override", Value: cfg.Agents.API, Kind: "string"},
		{Key: "agents.model", Label: "Model", Value: cfg.Agents.Model, Kind: "string"},
		{Key: "agents.enable_reasoning", Label: "Reasoning", Value: strconv.FormatBool(cfg.Agents.EnableReasoning), Kind: "bool"},
		{Key: "agents.reasoning_effort", Label: "Reasoning effort", Value: cfg.Agents.ReasoningEffort, Kind: "string"},
		{Key: "agents.temperature", Label: "Temperature", Value: formatFloat(cfg.Agents.Temperature), Kind: "float"},
		{Key: "agents.max_tokens", Label: "Max tokens", Value: strconv.Itoa(cfg.Agents.MaxTokens), Kind: "int"},
		{Key: "tools.web.search_provider", Label: "Web search provider", Value: cfg.Tools.Web.SearchProvider, Kind: "string", RestartRequired: true},
		{Key: "tools.web.search_base_url", Label: "Web search base URL", Value: cfg.Tools.Web.SearchBaseURL, Kind: "string", RestartRequired: true},
		{Key: "tools.web.search_max_results", Label: "Web max results", Value: strconv.Itoa(cfg.Tools.Web.SearchMaxResults), Kind: "int", RestartRequired: true},
		{Key: "tools.exec.enabled", Label: "Shell tool enabled", Value: strconv.FormatBool(cfg.Tools.Exec.Enabled), Kind: "bool", RestartRequired: true},
		{Key: "gateway.host", Label: "Gateway host", Value: cfg.Gateway.Host, Kind: "string", RestartRequired: true},
		{Key: "gateway.port", Label: "Gateway port", Value: strconv.Itoa(cfg.Gateway.Port), Kind: "int", RestartRequired: true},
	}
}

// SaveConfigFields validates and persists edited config field values.
func (s *ManagementService) SaveConfigFields(values map[string]string) (bool, error) {
	if s == nil || s.cfg == nil {
		return false, fmt.Errorf("config is not available")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	next := *s.cfg
	restartRequired := false
	patch := map[string]any{}
	for _, field := range configFields(&next) {
		raw, ok := values[field.Key]
		if !ok {
			continue
		}
		value, err := parseConfigField(field, raw)
		if err != nil {
			return false, err
		}
		if field.RestartRequired {
			restartRequired = true
		}
		applyConfigValue(&next, field.Key, value)
		addConfigPatchValue(patch, field.Key, value)
	}
	apply, err := s.prepareSettings(next.Agents)
	if err != nil {
		return false, err
	}
	if s.configPath != "" {
		if err := config.PatchConfigFile(s.configPath, patch); err != nil {
			return false, err
		}
	}
	s.cfg.Agents, s.cfg.Tools, s.cfg.Gateway = next.Agents, next.Tools, next.Gateway
	if apply != nil {
		apply()
	}
	return restartRequired, nil
}

func (s *ManagementService) prepareSettings(settings config.AgentDefaults) (func(), error) {
	if s.prepareHotApply == nil {
		return nil, nil
	}
	return s.prepareHotApply(settings)
}

func parseConfigField(field ConfigFieldView, raw string) (any, error) {
	raw = strings.TrimSpace(raw)
	switch field.Kind {
	case "bool":
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("%s must be true or false", field.Key)
		}
		return value, nil
	case "int":
		value, err := strconv.Atoi(raw)
		if err != nil {
			return nil, fmt.Errorf("%s must be an integer", field.Key)
		}
		return value, nil
	case "float":
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("%s must be a number", field.Key)
		}
		return value, nil
	default:
		return raw, nil
	}
}

func applyConfigValue(cfg *config.Config, key string, value any) {
	switch key {
	case "agents.provider":
		cfg.Agents.Provider = value.(string)
	case "agents.api":
		cfg.Agents.API = value.(string)
	case "agents.model":
		cfg.Agents.Model = value.(string)
	case "agents.enable_reasoning":
		cfg.Agents.EnableReasoning = value.(bool)
	case "agents.reasoning_effort":
		cfg.Agents.ReasoningEffort = value.(string)
	case "agents.temperature":
		cfg.Agents.Temperature = value.(float64)
	case "agents.max_tokens":
		cfg.Agents.MaxTokens = value.(int)
	case "tools.web.search_provider":
		cfg.Tools.Web.SearchProvider = value.(string)
	case "tools.web.search_base_url":
		cfg.Tools.Web.SearchBaseURL = value.(string)
	case "tools.web.search_max_results":
		cfg.Tools.Web.SearchMaxResults = value.(int)
	case "tools.exec.enabled":
		cfg.Tools.Exec.Enabled = value.(bool)
	case "gateway.host":
		cfg.Gateway.Host = value.(string)
	case "gateway.port":
		cfg.Gateway.Port = value.(int)
	}
}

func addConfigPatchValue(root map[string]any, key string, value any) {
	parts := strings.Split(key, ".")
	current := root
	for _, part := range parts[:len(parts)-1] {
		next, ok := current[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			current[part] = next
		}
		current = next
	}
	current[parts[len(parts)-1]] = value
}

func formatFloat(value float64) string {
	if value == 0 {
		return "0"
	}
	return strconv.FormatFloat(value, 'f', -1, 64)
}
