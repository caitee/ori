package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	orierrors "ori/internal/errors"
	"ori/internal/llm"
	"ori/internal/tool"
)

// MCPManagerOptions configures MCPManager.
type MCPManagerOptions struct {
	Config             *MCPConfig
	Cache              *MCPMetadataCache
	CachePath          string
	DirectToolRegistry tool.Registry
	ClientFactory      MCPClientFactory
	Now                func() time.Time
}

// MCPManager owns MCP sessions, metadata, cache refresh, and lifecycle.
type MCPManager struct {
	mu                 sync.Mutex
	config             *MCPConfig
	cache              *MCPMetadataCache
	cachePath          string
	clientFactory      MCPClientFactory
	now                func() time.Time
	sessions           map[string]*mcpSessionState
	directToolRegistry tool.Registry
	closed             bool
	connections        sync.WaitGroup
}

type mcpSessionState struct {
	active           int
	refreshStarted   uint64
	refreshPublished uint64
	ready            chan struct{} // Non-nil while the first caller is connecting.
	cancel           context.CancelFunc
	session          MCPClientSession
	lastUsed         time.Time
	failureUntil     time.Time
	lastError        string
}

// MCPServerStatus is a user-facing server status snapshot.
type MCPServerStatus struct {
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	Connected bool   `json:"connected"`
	Lifecycle string `json:"lifecycle"`
	Tools     int    `json:"tools"`
	Resources int    `json:"resources"`
	Prompts   int    `json:"prompts"`
	LastError string `json:"lastError,omitempty"`
}

// MCPServerCatalogItem describes a configured MCP server for model-facing
// discovery without exposing transport secrets.
type MCPServerCatalogItem struct {
	Name         string `json:"name"`
	DisplayName  string `json:"displayName,omitempty"`
	Enabled      bool   `json:"enabled"`
	Description  string `json:"description,omitempty"`
	Instructions string `json:"instructions,omitempty"`
	Tools        int    `json:"tools"`
	Resources    int    `json:"resources"`
	Prompts      int    `json:"prompts"`
}

// NewMCPManager creates a manager.
func NewMCPManager(opts MCPManagerOptions) *MCPManager {
	cfg := opts.Config
	if cfg == nil {
		cfg = &MCPConfig{Servers: map[string]MCPServerConfig{}}
	}
	if cfg.Servers == nil {
		cfg.Servers = map[string]MCPServerConfig{}
	}
	for name, server := range cfg.Servers {
		if !server.Enabled && !server.EnabledSet {
			server.Enabled = true
			cfg.Servers[name] = server
		}
	}
	if cfg.Settings.IdleTimeout == 0 {
		cfg.Settings.IdleTimeout = defaultMCPIdleTimeout
	}
	if cfg.Settings.FailureBackoff == 0 {
		cfg.Settings.FailureBackoff = defaultMCPBackoff
	}
	cache := opts.Cache
	if cache == nil {
		cache = &MCPMetadataCache{Version: mcpCacheVersion, Servers: map[string]MCPServerMetadata{}}
	}
	if cache.Servers == nil {
		cache.Servers = map[string]MCPServerMetadata{}
	}
	factory := opts.ClientFactory
	if factory == nil {
		factory = &sdkMCPClientFactory{}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	cachePath := opts.CachePath
	if cachePath == "" {
		cachePath = cfg.Settings.CachePath
	}
	m := &MCPManager{
		directToolRegistry: opts.DirectToolRegistry,
		config:             cfg,
		cache:              cache,
		cachePath:          cachePath,
		clientFactory:      factory,
		now:                now,
		sessions:           map[string]*mcpSessionState{},
	}
	m.publishDirectToolsLocked()
	return m
}

// Start opens eager and keep-alive sessions.
func (m *MCPManager) Start(ctx context.Context) error {
	var errs []string
	for _, server := range m.serverList() {
		if !server.Enabled {
			continue
		}
		if server.Lifecycle == MCPLifecycleEager || server.Lifecycle == MCPLifecycleKeepAlive {
			if err := m.ConnectServer(ctx, server.Name); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", server.Name, err))
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Close cancels pending connections, closes established sessions and waits for late dials.
func (m *MCPManager) Close() error {
	m.mu.Lock()
	m.closed = true
	var sessions []MCPClientSession
	for _, state := range m.sessions {
		if state.cancel != nil {
			state.cancel()
		}
		if state.session != nil {
			sessions = append(sessions, state.session)
		}
	}
	clear(m.sessions)
	m.mu.Unlock()

	var err error
	for _, session := range sessions {
		err = errors.Join(err, session.Close())
	}
	m.connections.Wait()
	return err
}

// Config returns the manager config.
func (m *MCPManager) Config() *MCPConfig {
	return m.config
}

// Status returns status for all configured servers.
func (m *MCPManager) Status() []MCPServerStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MCPServerStatus, 0, len(m.config.Servers))
	for _, server := range m.serverListLocked() {
		state := m.sessions[server.Name]
		meta, _ := m.visibleMetadataLocked(server.Name)
		status := MCPServerStatus{
			Name:      server.Name,
			Enabled:   server.Enabled,
			Lifecycle: string(server.Lifecycle),
			Tools:     len(meta.Tools),
			Resources: len(meta.Resources),
			Prompts:   len(meta.Prompts),
		}
		if state != nil {
			status.Connected = state.session != nil
			status.LastError = state.lastError
		}
		out = append(out, status)
	}
	return out
}

// ServerCatalog returns model-facing server summaries and cached metadata
// counts. Configured instructions override remote server instructions.
func (m *MCPManager) ServerCatalog() []MCPServerCatalogItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MCPServerCatalogItem, 0, len(m.config.Servers))
	for _, server := range m.serverListLocked() {
		meta, validMeta := m.visibleMetadataLocked(server.Name)
		item := MCPServerCatalogItem{
			Name:         server.Name,
			DisplayName:  server.Name,
			Enabled:      server.Enabled,
			Description:  strings.TrimSpace(server.Description),
			Instructions: strings.TrimSpace(server.Instructions),
		}
		if validMeta {
			if meta.DisplayName != "" {
				item.DisplayName = meta.DisplayName
			}
			if item.Instructions == "" {
				item.Instructions = strings.TrimSpace(meta.Instructions)
			}
			item.Tools = len(meta.Tools)
			item.Resources = len(meta.Resources)
			item.Prompts = len(meta.Prompts)
		}
		out = append(out, item)
	}
	return out
}

// SetServerEnabled updates one server's enabled flag. Disabling closes any
// active session immediately; callers handle persistence separately.
func (m *MCPManager) SetServerEnabled(ctx context.Context, name string, enabled bool) error {
	_ = ctx
	m.mu.Lock()
	server, ok := m.config.Servers[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("MCP server not found: %s", name)
	}
	if m.closed {
		m.mu.Unlock()
		return errors.New("MCP manager is closed")
	}
	server.Enabled = enabled
	server.EnabledSet = true
	m.config.Servers[name] = server
	var session MCPClientSession
	if state := m.sessions[name]; !enabled && state != nil {
		delete(m.sessions, name)
		if state.cancel != nil {
			state.cancel()
		}
		session = state.session
	}
	m.publishDirectToolsLocked()
	m.mu.Unlock()
	if session != nil {
		return session.Close()
	}
	return nil
}

// ConnectServer opens a session and refreshes metadata.
func (m *MCPManager) ConnectServer(ctx context.Context, name string) error {
	state, cfg, err := m.acquireSession(ctx, name)
	if err != nil {
		return err
	}
	defer m.releaseSession(state)
	m.mu.Lock()
	state.refreshStarted++
	sequence := state.refreshStarted
	startedAt := time.Now()
	m.mu.Unlock()
	listCtx, cancel := context.WithTimeout(ctx, toolTimeout(cfg))
	defer cancel()
	meta, err := collectMCPMetadata(listCtx, state.session, cfg)
	meta.UpdatedAt = startedAt
	if err != nil {
		return err
	}
	var disk *MCPMetadataCache
	if m.cachePath != "" {
		lock, err := lockCache(ctx, m.cachePath)
		if err != nil {
			return err
		}
		defer lock.Close()
		disk, err = LoadMCPMetadataCache(m.cachePath)
		if err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[name] != state {
		return fmt.Errorf("MCP connection changed during metadata refresh: %s", name)
	}
	if sequence < state.refreshPublished {
		return nil
	}
	if disk != nil {
		// Other processes share the cache file but have independent sessions.
		cached, ok := disk.Servers[name]
		if ok && cached.ConfigHash == meta.ConfigHash && cached.UpdatedAt.After(meta.UpdatedAt) {
			meta = cached
		} else {
			disk.Servers[name] = meta
			if err := disk.Save(m.cachePath); err != nil {
				return err
			}
		}
	}
	next := &MCPMetadataCache{Version: mcpCacheVersion, Servers: maps.Clone(m.cache.Servers)}
	next.Servers[name] = meta
	state.refreshPublished = sequence
	m.cache = next
	m.publishDirectToolsLocked()
	return nil
}

// visibleMetadataLocked limits the shared disk catalog to this manager's active configuration.
func (m *MCPManager) visibleMetadataLocked(name string) (MCPServerMetadata, bool) {
	cfg, ok := m.config.Servers[name]
	if !ok || !cfg.Enabled {
		return MCPServerMetadata{}, false
	}
	meta, ok := m.cache.Servers[name]
	if !ok || meta.ConfigHash != HashMCPServerConfig(cfg) {
		return MCPServerMetadata{}, false
	}
	return meta, true
}

// ListTools returns tools for one server or all servers.
func (m *MCPManager) ListTools(ctx context.Context, serverName string) ([]MCPToolMeta, error) {
	if err := m.ensureMetadata(ctx, serverName); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MCPToolMeta
	for name := range m.config.Servers {
		if serverName != "" && name != serverName {
			continue
		}
		meta, ok := m.visibleMetadataLocked(name)
		if !ok {
			continue
		}
		for _, tool := range meta.Tools {
			tool.ServerName = name
			out = append(out, tool)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServerName == out[j].ServerName {
			return out[i].Name < out[j].Name
		}
		return out[i].ServerName < out[j].ServerName
	})
	return out, nil
}

// ListResources returns resources for one server or all servers.
func (m *MCPManager) ListResources(ctx context.Context, serverName string) ([]MCPResourceMeta, error) {
	if err := m.ensureMetadata(ctx, serverName); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MCPResourceMeta
	for name := range m.config.Servers {
		if serverName != "" && name != serverName {
			continue
		}
		meta, ok := m.visibleMetadataLocked(name)
		if !ok {
			continue
		}
		for _, item := range meta.Resources {
			item.ServerName = name
			out = append(out, item)
		}
	}
	return out, nil
}

// ListPrompts returns prompt metadata for one server or all servers.
func (m *MCPManager) ListPrompts(ctx context.Context, serverName string) ([]MCPPromptMeta, error) {
	if err := m.ensureMetadata(ctx, serverName); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MCPPromptMeta
	for name := range m.config.Servers {
		if serverName != "" && name != serverName {
			continue
		}
		meta, ok := m.visibleMetadataLocked(name)
		if !ok {
			continue
		}
		for _, item := range meta.Prompts {
			item.ServerName = name
			out = append(out, item)
		}
	}
	return out, nil
}

// SearchTools returns tools whose server/name/description include query.
func (m *MCPManager) SearchTools(ctx context.Context, query string) ([]MCPToolMeta, error) {
	tools, err := m.ListTools(ctx, "")
	if err != nil {
		return nil, err
	}
	terms := mcpQueryTerms(query)
	if len(terms) == 0 {
		return tools, nil
	}
	catalog := map[string]MCPServerCatalogItem{}
	for _, item := range m.ServerCatalog() {
		catalog[item.Name] = item
	}
	type scoredTool struct {
		tool  MCPToolMeta
		score int
	}
	scored := make([]scoredTool, 0, len(tools))
	for _, tool := range tools {
		server := catalog[tool.ServerName]
		score := mcpRelevanceScore(terms, mcpToolSearchText(tool, server))
		if score > 0 {
			scored = append(scored, scoredTool{tool: tool, score: score})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		if scored[i].tool.ServerName == scored[j].tool.ServerName {
			return scored[i].tool.Name < scored[j].tool.Name
		}
		return scored[i].tool.ServerName < scored[j].tool.ServerName
	})
	out := make([]MCPToolMeta, 0, len(scored))
	for _, item := range scored {
		out = append(out, item.tool)
	}
	return out, nil
}

// DescribeTool returns metadata for one tool.
func (m *MCPManager) DescribeTool(ctx context.Context, serverName, toolName string) (MCPToolMeta, error) {
	if serverName == "" || toolName == "" {
		return MCPToolMeta{}, fmt.Errorf("server and tool are required")
	}
	tools, err := m.ListTools(ctx, serverName)
	if err != nil {
		return MCPToolMeta{}, err
	}
	for _, tool := range tools {
		if tool.Name == toolName {
			return tool, nil
		}
	}
	return MCPToolMeta{}, fmt.Errorf("MCP tool not found: %s/%s", serverName, toolName)
}

// CallTool calls a server tool.
func (m *MCPManager) CallTool(ctx context.Context, serverName, toolName string, args map[string]any) (MCPCallResult, error) {
	if serverName == "" || toolName == "" {
		return MCPCallResult{}, fmt.Errorf("server and tool are required")
	}
	m.mu.Lock()
	cfg, configured := m.config.Servers[serverName]
	m.mu.Unlock()
	if configured && !allowedRemoteTool(toolName, cfg) {
		return MCPCallResult{}, orierrors.New(orierrors.CategoryTool, orierrors.SeverityError, orierrors.CodeToolNotAllowed,
			fmt.Sprintf("MCP tool %s/%s is not enabled for calls", serverName, toolName))
	}
	state, server, err := m.acquireSession(ctx, serverName)
	if err != nil {
		return MCPCallResult{}, err
	}
	defer m.releaseSession(state)
	ctx, cancel := context.WithTimeout(ctx, toolTimeout(server))
	defer cancel()
	result, err := state.session.CallTool(ctx, toolName, args)
	if err != nil {
		return MCPCallResult{}, err
	}
	if result.IsError {
		return result, errors.New(callResultText(result))
	}
	return result, nil
}

// ReadResource reads a server resource.
func (m *MCPManager) ReadResource(ctx context.Context, serverName, uri string) (MCPCallResult, error) {
	if serverName == "" || uri == "" {
		return MCPCallResult{}, fmt.Errorf("server and uri are required")
	}
	state, server, err := m.acquireSession(ctx, serverName)
	if err != nil {
		return MCPCallResult{}, err
	}
	defer m.releaseSession(state)
	ctx, cancel := context.WithTimeout(ctx, toolTimeout(server))
	defer cancel()
	return state.session.ReadResource(ctx, uri)
}

// GetPrompt fetches a rendered prompt.
func (m *MCPManager) GetPrompt(ctx context.Context, serverName, name string, args map[string]any) (MCPCallResult, error) {
	if serverName == "" || name == "" {
		return MCPCallResult{}, fmt.Errorf("server and name are required")
	}
	state, server, err := m.acquireSession(ctx, serverName)
	if err != nil {
		return MCPCallResult{}, err
	}
	defer m.releaseSession(state)
	ctx, cancel := context.WithTimeout(ctx, toolTimeout(server))
	defer cancel()
	return state.session.GetPrompt(ctx, name, args)
}

// Called with the manager lock (or during construction), so a stale registry
// snapshot cannot replace a newer one after a concurrent refresh or toggle.
func (m *MCPManager) publishDirectToolsLocked() {
	if m.directToolRegistry == nil {
		return
	}
	used := map[string]bool{}
	var out []tool.AgentTool
	for _, server := range m.serverListLocked() {
		if !server.Enabled {
			continue
		}
		meta, ok := m.cache.Servers[server.Name]
		if !ok || meta.ConfigHash != HashMCPServerConfig(server) {
			continue
		}
		selector := m.config.Settings.DirectTools
		if server.DirectTools.Explicit || server.DirectTools.Enabled() {
			selector = server.DirectTools
		}
		if !selector.Enabled() {
			continue
		}
		for _, remoteTool := range meta.Tools {
			if !selector.Contains(remoteTool.Name) || !allowedRemoteTool(remoteTool.Name, server) {
				continue
			}
			name := stableMCPDirectToolName(server.Name, remoteTool.Name, used)
			used[name] = true
			out = append(out, newMCPDirectToolWithPurpose(m, name, server.Name, remoteTool, mcpServerPurpose(server, meta)))
		}
	}
	m.directToolRegistry.ReplaceMatching(isMCPDirectTool, out)
}

// RelevantDirectTools builds direct wrappers for cached MCP tools relevant to
// the current user request. It is intentionally independent from directTools
// configuration so long-tail tools can be offered per turn without loading all
// schemas upfront.
func (m *MCPManager) RelevantDirectTools(query string, limit int) []tool.AgentTool {
	terms := mcpQueryTerms(query)
	if len(terms) == 0 || limit == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	type candidate struct {
		server  MCPServerConfig
		meta    MCPServerMetadata
		tool    MCPToolMeta
		score   int
		sortKey string
	}
	candidates := make([]candidate, 0)
	for _, server := range m.serverListLocked() {
		if !server.Enabled {
			continue
		}
		meta, ok := m.cache.Servers[server.Name]
		if !ok || meta.ConfigHash != HashMCPServerConfig(server) {
			continue
		}
		catalog := MCPServerCatalogItem{
			Name:         server.Name,
			DisplayName:  server.Name,
			Description:  strings.TrimSpace(server.Description),
			Instructions: strings.TrimSpace(server.Instructions),
		}
		if meta.DisplayName != "" {
			catalog.DisplayName = meta.DisplayName
		}
		if catalog.Instructions == "" {
			catalog.Instructions = strings.TrimSpace(meta.Instructions)
		}
		for _, remoteTool := range meta.Tools {
			if !allowedRemoteTool(remoteTool.Name, server) {
				continue
			}
			remoteTool.ServerName = server.Name
			score := mcpRelevanceScore(terms, mcpToolSearchText(remoteTool, catalog))
			if score == 0 {
				continue
			}
			candidates = append(candidates, candidate{
				server:  server,
				meta:    meta,
				tool:    remoteTool,
				score:   score,
				sortKey: server.Name + "/" + remoteTool.Name,
			})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].sortKey < candidates[j].sortKey
	})
	if limit > 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}
	used := map[string]bool{}
	out := make([]tool.AgentTool, 0, len(candidates))
	for _, item := range candidates {
		name := stableMCPDirectToolName(item.server.Name, item.tool.Name, used)
		used[name] = true
		out = append(out, newMCPDirectToolWithPurpose(
			m, name, item.server.Name, item.tool, mcpServerPurpose(item.server, item.meta),
		))
	}
	return out
}

func (m *MCPManager) ensureMetadata(ctx context.Context, serverName string) error {
	targets := m.serverList()
	for _, server := range targets {
		if serverName != "" && server.Name != serverName {
			continue
		}
		if !server.Enabled {
			continue
		}
		m.mu.Lock()
		meta, ok := m.cache.Servers[server.Name]
		valid := ok && meta.ConfigHash == HashMCPServerConfig(server)
		m.mu.Unlock()
		if valid {
			continue
		}
		if err := m.ConnectServer(ctx, server.Name); err != nil {
			return err
		}
	}
	return nil
}

func (m *MCPManager) acquireSession(ctx context.Context, name string) (*mcpSessionState, MCPServerConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeIdleLocked()
	for {
		server, ok := m.config.Servers[name]
		if err := ctx.Err(); err != nil {
			return nil, server, err
		}
		if m.closed {
			return nil, server, errors.New("MCP manager is closed")
		}
		if !ok {
			return nil, server, fmt.Errorf("MCP server not found: %s", name)
		}
		if !server.Enabled {
			return nil, server, fmt.Errorf("MCP server disabled: %s", name)
		}
		state := m.sessions[name]
		now := m.now()
		if state != nil {
			if state.ready != nil {
				ready := state.ready
				m.mu.Unlock()
				select {
				case <-ready:
				case <-ctx.Done():
				}
				m.mu.Lock()
				continue
			}
			if now.Before(state.failureUntil) {
				return nil, server, fmt.Errorf("MCP server %s is in backoff: %s", name, state.lastError)
			}
			if state.session != nil {
				state.active++
				return state, server, nil
			}
		}

		// SSE transports keep their opening HTTP request for the life of the
		// session. Cancellation follows this caller only during the handshake.
		dialCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		stop := context.AfterFunc(ctx, cancel)
		state = &mcpSessionState{ready: make(chan struct{}), cancel: cancel}
		m.sessions[name] = state
		m.connections.Add(1)
		defer m.connections.Done()
		m.mu.Unlock()
		session, err := m.clientFactory.Connect(dialCtx, server)
		stop()
		m.mu.Lock()
		close(state.ready)
		state.ready = nil
		if m.sessions[name] != state || ctx.Err() != nil {
			cancel()
			if m.sessions[name] == state {
				delete(m.sessions, name)
			}
			if session != nil {
				m.mu.Unlock()
				err = errors.Join(err, session.Close())
				m.mu.Lock()
			}
			return nil, server, errors.Join(fmt.Errorf("MCP connection cancelled: %s", name), ctx.Err(), err)
		}
		if err != nil {
			cancel()
			state.cancel = nil
			state.failureUntil = m.now().Add(m.config.Settings.FailureBackoff)
			state.lastError = err.Error()
			return nil, server, err
		}
		state.session = session
		state.active = 1
		if watcher, ok := session.(interface{ Wait() error }); ok {
			m.connections.Add(1)
			go m.watchSession(name, state, watcher)
		}
		return state, server, nil
	}
}

// SDK sessions can close remotely while the manager is idle.
func (m *MCPManager) watchSession(name string, state *mcpSessionState, watcher interface{ Wait() error }) {
	defer m.connections.Done()
	_ = watcher.Wait()
	m.mu.Lock()
	if m.sessions[name] != state {
		m.mu.Unlock()
		return // The caller that detached it owns Close.
	}
	delete(m.sessions, name)
	state.cancel()
	m.mu.Unlock()
	_ = state.session.Close()
}

func (m *MCPManager) releaseSession(state *mcpSessionState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state.active--
	if state.active == 0 {
		state.lastUsed = m.now()
	}
}

func (m *MCPManager) closeIdleLocked() {
	if m.config.Settings.IdleTimeout <= 0 {
		return
	}
	now := m.now()
	for name, state := range m.sessions {
		server := m.config.Servers[name]
		if server.Lifecycle == MCPLifecycleKeepAlive {
			continue
		}
		if state.active != 0 || state.session == nil || state.lastUsed.IsZero() || now.Sub(state.lastUsed) < m.config.Settings.IdleTimeout {
			continue
		}
		state.cancel()
		_ = state.session.Close()
		delete(m.sessions, name)
	}
}

func (m *MCPManager) serverList() []MCPServerConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.serverListLocked()
}

func (m *MCPManager) serverListLocked() []MCPServerConfig {
	out := make([]MCPServerConfig, 0, len(m.config.Servers))
	for name, server := range m.config.Servers {
		server.Name = name
		out = append(out, server)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func mcpToolSearchText(tool MCPToolMeta, server MCPServerCatalogItem) string {
	return strings.ToLower(strings.Join([]string{
		tool.ServerName,
		server.DisplayName,
		server.Description,
		server.Instructions,
		tool.Name,
		tool.Description,
	}, " "))
}

func mcpRelevanceScore(terms []string, text string) int {
	score := 0
	for _, term := range terms {
		if term != "" && strings.Contains(text, term) {
			score++
		}
	}
	return score
}

func mcpQueryTerms(query string) []string {
	query = strings.ToLower(query)
	raw := strings.FieldsFunc(query, func(r rune) bool {
		return !(r == '_' || r == '-' || r == '.' || unicode.IsLetter(r) || unicode.IsDigit(r))
	})
	seen := map[string]bool{}
	terms := make([]string, 0, len(raw))
	for _, term := range raw {
		term = strings.Trim(term, "_-.")
		if len(term) < 3 || mcpSearchStopWords[term] || seen[term] {
			continue
		}
		seen[term] = true
		terms = append(terms, term)
	}
	return terms
}

var mcpSearchStopWords = map[string]bool{
	"and":    true,
	"for":    true,
	"need":   true,
	"needs":  true,
	"please": true,
	"take":   true,
	"task":   true,
	"the":    true,
	"tool":   true,
	"use":    true,
	"with":   true,
}

func collectMCPMetadata(ctx context.Context, session MCPClientSession, server MCPServerConfig) (MCPServerMetadata, error) {
	meta := MCPServerMetadata{
		ConfigHash:   HashMCPServerConfig(server),
		DisplayName:  strings.TrimSpace(session.ServerDisplayName()),
		Instructions: strings.TrimSpace(session.ServerInstructions()),
	}
	tools, err := session.ListTools(ctx)
	if err != nil {
		return meta, err
	}
	for _, item := range tools {
		if !allowedRemoteTool(item.Name, server) {
			continue
		}
		item.ServerName = server.Name
		meta.Tools = append(meta.Tools, item)
	}
	resources, err := session.ListResources(ctx)
	if err != nil {
		return meta, err
	}
	for _, item := range resources {
		item.ServerName = server.Name
		meta.Resources = append(meta.Resources, item)
	}
	prompts, err := session.ListPrompts(ctx)
	if err != nil {
		return meta, err
	}
	for _, item := range prompts {
		item.ServerName = server.Name
		meta.Prompts = append(meta.Prompts, item)
	}
	return meta, nil
}

func toolTimeout(server MCPServerConfig) time.Duration {
	if server.ToolTimeout > 0 {
		return time.Duration(server.ToolTimeout) * time.Second
	}
	if server.Timeout > 0 {
		return time.Duration(server.Timeout) * time.Second
	}
	return 30 * time.Second
}

func callResultText(result MCPCallResult) string {
	if len(result.Content) == 0 {
		return "MCP tool returned an error"
	}
	var parts []string
	for _, c := range result.Content {
		switch text := c.(type) {
		case llm.TextContent:
			parts = append(parts, text.Text)
		default:
			data, _ := json.Marshal(text)
			parts = append(parts, string(data))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func excluded(name string, exclusions []string) bool {
	for _, item := range exclusions {
		if item == name {
			return true
		}
	}
	return false
}

func allowedRemoteTool(name string, server MCPServerConfig) bool {
	if excluded(name, server.ExcludeTools) {
		return false
	}
	if len(server.EnabledTools) == 0 {
		return true
	}
	for _, item := range server.EnabledTools {
		if item == name {
			return true
		}
	}
	return false
}
