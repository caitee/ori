package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/skills"
	"ori/internal/tool"
	"ori/internal/tool/mcp"
)

func TestManagementToggleSkillPersistsAndAppliesVisibility(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	configPath := filepath.Join(tmp, "config.json")
	writeManagementTestFile(t, configPath, `{
		"providers": {"openai": {"api_key": "secret"}}
	}`)
	skillsDir := filepath.Join(tmp, "skills")
	writeManagementSkill(t, filepath.Join(skillsDir, "demo", "SKILL.md"), "demo")
	loader := skills.NewSkillLoader(skillsDir, filepath.Join(tmp, "no-builtins"))
	applied := 0
	mgmt := NewManagementService(ManagementOptions{
		Config:      &config.Config{SourcePath: configPath},
		ConfigPath:  configPath,
		SkillLoader: loader,
		PrepareHotApply: func(config.AgentDefaults) (func(), error) {
			return func() { applied++ }, nil
		},
	})

	enabled, err := mgmt.ToggleSkill("demo")
	if err != nil {
		t.Fatalf("ToggleSkill: %v", err)
	}
	if enabled {
		t.Fatal("expected disabled skill")
	}
	if got := loader.ListSkillNames(false); len(got) != 0 {
		t.Fatalf("disabled skill should be hidden, got %v", got)
	}
	if applied != 1 {
		t.Fatalf("hot apply count = %d; want 1", applied)
	}
	var raw map[string]any
	readManagementJSON(t, configPath, &raw)
	if raw["providers"].(map[string]any)["openai"].(map[string]any)["api_key"] != "secret" {
		t.Fatalf("provider secret was not preserved: %#v", raw)
	}
	disabled := raw["skills"].(map[string]any)["disabled"].([]any)
	if len(disabled) != 1 || disabled[0] != "demo" {
		t.Fatalf("disabled = %#v; want demo", disabled)
	}
}

func TestManagementSaveConfigFieldsPersistsAndReportsRestart(t *testing.T) {
	tmp := t.TempDir()
	configPath := filepath.Join(tmp, "config.json")
	writeManagementTestFile(t, configPath, `{"custom": {"keep": true}}`)
	cfg := &config.Config{SourcePath: configPath}
	applied := 0
	mgmt := NewManagementService(ManagementOptions{
		Config:     cfg,
		ConfigPath: configPath,
		PrepareHotApply: func(config.AgentDefaults) (func(), error) {
			return func() { applied++ }, nil
		},
	})

	restart, err := mgmt.SaveConfigFields(map[string]string{
		"agents.provider":              "anthropic",
		"agents.model":                 "claude-test",
		"agents.enable_reasoning":      "true",
		"agents.temperature":           "0.2",
		"agents.max_tokens":            "1234",
		"tools.web.search_max_results": "9",
	})
	if err != nil {
		t.Fatalf("SaveConfigFields: %v", err)
	}
	if !restart {
		t.Fatalf("expected restart-required flag for web settings")
	}
	if applied != 1 {
		t.Fatalf("hot apply count = %d; want 1", applied)
	}
	if cfg.Agents.Provider != "anthropic" || cfg.Agents.Model != "claude-test" || !cfg.Agents.EnableReasoning {
		t.Fatalf("config not updated: %+v", cfg.Agents)
	}
	if cfg.Tools.Web.SearchMaxResults != 9 {
		t.Fatalf("web max results = %d; want 9", cfg.Tools.Web.SearchMaxResults)
	}
	var raw map[string]any
	readManagementJSON(t, configPath, &raw)
	if raw["custom"].(map[string]any)["keep"] != true {
		t.Fatalf("custom field was not preserved: %#v", raw)
	}
}

func TestManagementToggleMCPServerRefreshesDirectTools(t *testing.T) {
	tmp := t.TempDir()
	mcpPath := filepath.Join(tmp, "mcp.json")
	server := mcp.MCPServerConfig{Name: "alpha", Command: "server", Enabled: true}
	reg := tool.NewRegistry()
	manager := mcp.NewMCPManager(mcp.MCPManagerOptions{
		DirectToolRegistry: reg,
		Config: &mcp.MCPConfig{
			Settings: mcp.MCPSettings{DirectTools: mcp.DirectToolSelector{All: true}},
			Servers:  map[string]mcp.MCPServerConfig{"alpha": server},
		},
		Cache: &mcp.MCPMetadataCache{Servers: map[string]mcp.MCPServerMetadata{
			"alpha": {
				ConfigHash: mcp.HashMCPServerConfig(server),
				Tools: []mcp.MCPToolMeta{{
					Name:        "echo",
					Description: "echo input",
					InputSchema: map[string]any{"type": "object"},
				}},
			},
		}},
	})
	reg.Register(mcp.NewMCPProxyTool(manager))
	reg.Register(mcp.NewMCPSearchTool(manager))
	reg.Register(mcp.NewMCPDescribeTool(manager))
	reg.Register(mcp.NewMCPCallTool(manager))
	if !reg.Has("mcp_alpha_echo") {
		t.Fatalf("expected direct MCP tool before toggle")
	}
	mgmt := NewManagementService(ManagementOptions{
		Config:     &config.Config{},
		MCPPath:    mcpPath,
		MCPManager: manager,
	})

	if _, err := mgmt.ToggleMCPServer(context.Background(), "alpha"); err != nil {
		t.Fatalf("ToggleMCPServer: %v", err)
	}
	if reg.Has("mcp_alpha_echo") {
		t.Fatalf("direct MCP tool should be removed after disabling server")
	}
	for _, name := range []string{"mcp_search", "mcp_describe", "mcp_call"} {
		if !reg.Has(name) {
			t.Fatalf("semantic MCP tool %q should not be removed during direct refresh", name)
		}
	}
	var raw map[string]any
	readManagementJSON(t, mcpPath, &raw)
	alpha := raw["mcpServers"].(map[string]any)["alpha"].(map[string]any)
	if alpha["enabled"] != false {
		t.Fatalf("persisted enabled = %#v; want false", alpha["enabled"])
	}
}

func TestMCPSearchAndManagementRefreshPublishDirectToolsOnce(t *testing.T) {
	server := mcp.MCPServerConfig{Name: "alpha", Command: "server", Enabled: true}
	factory := &managementMCPFactory{
		tools: []mcp.MCPToolMeta{{
			Name:        "echo",
			Description: "echo input",
			InputSchema: map[string]any{"type": "object"},
		}},
	}
	reg := &publicationCounter{Registry: tool.NewRegistry()}
	manager := mcp.NewMCPManager(mcp.MCPManagerOptions{
		DirectToolRegistry: reg,
		ClientFactory:      factory,
		Config: &mcp.MCPConfig{
			Settings: mcp.MCPSettings{DirectTools: mcp.DirectToolSelector{All: true}},
			Servers:  map[string]mcp.MCPServerConfig{"alpha": server},
		},
	})
	reg.Register(mcp.NewMCPProxyTool(manager))
	reg.Register(mcp.NewMCPSearchTool(manager))
	if reg.Has("mcp_alpha_echo") {
		t.Fatalf("direct MCP tool should not exist before metadata refresh")
	}
	mgmt := NewManagementService(ManagementOptions{
		Config:     &config.Config{},
		MCPManager: manager,
	})

	if _, err := reg.Execute(context.Background(), "mcp_search", "search-1", map[string]any{
		"query": "echo",
	}, nil); err != nil {
		t.Fatalf("mcp_search: %v", err)
	}
	if !reg.Has("mcp_alpha_echo") {
		t.Fatalf("direct MCP tool should be registered after mcp_search refreshes metadata")
	}
	before := reg.publications
	if err := mgmt.RefreshMCPServer(t.Context(), "alpha"); err != nil {
		t.Fatal(err)
	}
	if got := reg.publications - before; got != 1 {
		t.Fatalf("one manual refresh published %d tool sets", got)
	}

}

func writeManagementSkill(t *testing.T, path, name string) {
	t.Helper()
	writeManagementTestFile(t, path, `---
name: `+name+`
description: "Demo skill"
---

# Demo
`)
}

type managementMCPFactory struct {
	tools []mcp.MCPToolMeta
}

func (f *managementMCPFactory) Connect(ctx context.Context, cfg mcp.MCPServerConfig) (mcp.MCPClientSession, error) {
	return &managementMCPSession{factory: f}, nil
}

type managementMCPSession struct {
	factory *managementMCPFactory
}

func (s *managementMCPSession) ListTools(ctx context.Context) ([]mcp.MCPToolMeta, error) {
	return s.factory.tools, nil
}

func (s *managementMCPSession) CallTool(ctx context.Context, name string, args map[string]any) (mcp.MCPCallResult, error) {
	return mcp.MCPCallResult{Content: []llm.Content{llm.TextContent{Text: "ok"}}}, nil
}

func (s *managementMCPSession) ListResources(ctx context.Context) ([]mcp.MCPResourceMeta, error) {
	return nil, nil
}

func (s *managementMCPSession) ReadResource(ctx context.Context, uri string) (mcp.MCPCallResult, error) {
	return mcp.MCPCallResult{}, nil
}

func (s *managementMCPSession) ListPrompts(ctx context.Context) ([]mcp.MCPPromptMeta, error) {
	return nil, nil
}

func (s *managementMCPSession) GetPrompt(ctx context.Context, name string, args map[string]any) (mcp.MCPCallResult, error) {
	return mcp.MCPCallResult{}, nil
}

func (s *managementMCPSession) ServerInstructions() string { return "" }

func (s *managementMCPSession) ServerDisplayName() string { return "" }

func (s *managementMCPSession) Close() error { return nil }

func writeManagementTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func readManagementJSON(t *testing.T, path string, dest any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		t.Fatalf("Unmarshal: %v\n%s", err, string(data))
	}
}

func TestConfigWriteFailureLeavesRuntimeAndConfigAlone(t *testing.T) {
	// A directory at the file path makes the write fail on every platform.
	cfg := &config.Config{Agents: config.AgentDefaults{Model: "original"}}
	mgmt := NewManagementService(ManagementOptions{Config: cfg, ConfigPath: t.TempDir(), PrepareHotApply: func(config.AgentDefaults) (func(), error) {
		return func() { t.Error("applied a failed write") }, nil
	}})
	if _, err := mgmt.SaveConfigFields(map[string]string{"agents.model": "edited"}); err == nil || cfg.Agents.Model != "original" {
		t.Fatalf("failed write: err=%v model=%s", err, cfg.Agents.Model)
	}
}

type publicationCounter struct {
	tool.Registry
	publications int
}

func (r *publicationCounter) ReplaceMatching(match func(tool.AgentTool) bool, replacements []tool.AgentTool) {
	r.publications++
	r.Registry.ReplaceMatching(match, replacements)
}
