package app

import (
	"fmt"
	"strings"

	"ori/internal/channels"
	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/llm/protocol"
	"ori/internal/skills"
	"ori/internal/tools/cron"
	"ori/internal/tools/fs"
	"ori/internal/tools/mcp"
	"ori/internal/tools/message"
	"ori/internal/tools/shell"
	"ori/internal/tools/web"
)

func (a *App) configureDefaults() error {
	if err := registerConnections(a.Config.Providers, a.LLMRegistry); err != nil {
		return err
	}
	for _, ch := range channels.Setups(a.Config.Channels, a.Bus) {
		if ch.Enabled {
			a.ChannelManager.Register(ch.Adapter)
		}
	}
	reg := a.ToolRegistry
	reg.Register(skills.NewReadTool(a.SkillLoader))
	reg.Register(message.NewMessageTool(a.ChannelManager.Send))
	reg.Register(crontool.NewCronTool(a.CronService))
	exec := a.Config.Tools.Exec
	if exec.Enabled {
		var hook shell.ShellSpawnHook
		if len(exec.Allow) > 0 || len(exec.Deny) > 0 {
			hook = shell.AllowDenyHook(exec.Allow, exec.Deny)
		}
		reg.Register(shell.NewShellTool(shell.ShellToolOptions{SpawnHook: hook}))
	}
	webCfg := a.Config.Tools.Web
	reg.Register(web.NewWebToolWithConfig(&web.WebSearchConfig{Provider: webCfg.SearchProvider, APIKey: webCfg.SearchAPIKey, BaseURL: webCfg.SearchBaseURL, MaxResults: webCfg.SearchMaxResults}))
	files, err := fs.OpenFilesystem(a.Config.Agents.Workspace, a.Config.Tools.Workspace.AllowedDirs)
	if err != nil {
		return err
	}
	a.files = files
	reg.Register(fs.NewReadFileTool(files))
	reg.Register(fs.NewWriteFileTool(files))
	reg.Register(fs.NewEditFileTool(files))
	reg.Register(fs.NewListDirTool(files))
	reg.Register(fs.NewGlobTool(files))
	reg.Register(fs.NewFindTool(files))
	return a.configureMCP()
}

func (a *App) configureMCP() error {
	cfg := a.Config
	workspace := cfg.Agents.Workspace
	mcpCfg, err := mcp.LoadMCPConfig(mcp.MCPConfigLoadOptions{
		Workspace: workspace,
		Inline:    cfg.Tools.MCP,
	})
	if err != nil {
		return err
	}
	cache, err := mcp.LoadMCPMetadataCache(mcpCfg.Settings.CachePath)
	if err != nil {
		return err
	}
	a.MCPManager = mcp.NewMCPManager(mcp.MCPManagerOptions{
		Config:    mcpCfg,
		Cache:     cache,
		CachePath: mcpCfg.Settings.CachePath,
	})
	reg := a.ToolRegistry
	a.MCPManager.SetMetadataChangeHook(func() {
		refreshMCPDirectTools(reg, a.MCPManager)
	})

	reg.Register(mcp.NewMCPProxyTool(a.MCPManager))
	reg.Register(mcp.NewMCPSearchTool(a.MCPManager))
	reg.Register(mcp.NewMCPDescribeTool(a.MCPManager))
	reg.Register(mcp.NewMCPCallTool(a.MCPManager))
	refreshMCPDirectTools(reg, a.MCPManager)
	return nil
}

func registerConnections(cfg config.ProvidersConfig, reg *llm.Registry) error {
	register := func(name string, conn config.Connection) error {
		client, err := protocol.New(conn.API, conn.APIBase, conn.APIKey)
		if err != nil {
			return fmt.Errorf("provider %q: %w", name, err)
		}
		client = client.WithResponses(protocol.ResponsesOptions{Store: conn.ResponsesStore, WebSearch: conn.ResponsesWebSearch, VectorStoreIDs: conn.ResponsesVectorStoreIDs})
		reg.Register(name, client, "config")
		return nil
	}
	for _, preset := range []struct {
		name, api, base, env string
		slot                 map[string]any
	}{
		{"openai", protocol.Chat, "https://api.openai.com/v1", "OPENAI_API_KEY", cfg.OpenAI},
		{"openrouter", protocol.Chat, "https://openrouter.ai/api/v1", "OPENROUTER_API_KEY", cfg.OpenRouter},
		{"anthropic", protocol.Anthropic, "https://api.anthropic.com/v1", "ANTHROPIC_API_KEY", cfg.Anthropic},
	} {
		key := config.ProviderAPIKey(preset.slot, preset.env)
		if key == "" {
			continue
		}
		base, _ := preset.slot["api_base"].(string)
		if base == "" {
			base = preset.base
		} else if preset.api == protocol.Anthropic {
			// Legacy Anthropic configuration specified the root rather than its /v1 base.
			base = strings.TrimRight(base, "/")
			if !strings.HasSuffix(base, "/v1") {
				base += "/v1"
			}
		}
		if err := register(preset.name, config.Connection{API: preset.api, APIBase: base, APIKey: key}); err != nil {
			return err
		}
	}
	for name, conn := range cfg.Connections {
		switch name {
		case "", "auto", "openai", "openrouter", "anthropic":
			return fmt.Errorf("reserved connection name %q", name)
		}
		if err := register(name, conn); err != nil {
			return err
		}
	}
	return nil
}
