package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ori/internal/config"
)

func TestLoadMCPConfigMergesSourcesAndExpandsValues(t *testing.T) {
	t.Setenv("MCP_TOKEN", "secret-token")
	home := t.TempDir()
	workspace := t.TempDir()
	cachePath := filepath.Join(home, ".ori", "mcp-cache.json")

	global := filepath.Join(t.TempDir(), "global.json")
	writeTestFile(t, global, `{
		"settings": {
			"idleTimeout": 5,
			"cachePath": "`+cachePath+`",
			"directTools": false
		},
		"mcpServers": {
			"remote": {
				"url": "https://example.test/mcp",
				"headers": {"Authorization": "Bearer ${MCP_TOKEN}"},
				"lifecycle": "lazy"
			},
			"local": {
				"command": "~/bin/server",
				"args": ["--root", "${MCP_ROOT}"],
				"enabled": false
			}
		}
	}`)

	workspaceFile := filepath.Join(workspace, ".ori", "mcp.json")
	t.Setenv("MCP_ROOT", filepath.Join(workspace, "root"))
	writeTestFile(t, workspaceFile, `{
		"settings": {"idleTimeout": 12, "directTools": true},
		"mcpServers": {
			"remote": {
				"lifecycle": "keep-alive",
				"directTools": ["take_screenshot"]
			}
		}
	}`)

	cfg, err := LoadMCPConfig(MCPConfigLoadOptions{
		Paths:     []string{global, workspaceFile},
		HomeDir:   home,
		Workspace: workspace,
	})
	if err != nil {
		t.Fatalf("LoadMCPConfig: %v", err)
	}

	if cfg.Settings.IdleTimeout != 12*time.Second {
		t.Fatalf("idle timeout = %v", cfg.Settings.IdleTimeout)
	}
	if cfg.Settings.CachePath != cachePath {
		t.Fatalf("cache path = %q", cfg.Settings.CachePath)
	}
	if !cfg.Settings.DirectTools.All {
		t.Fatalf("expected workspace directTools override")
	}

	remote := cfg.Servers["remote"]
	if remote.URL != "https://example.test/mcp" {
		t.Fatalf("remote URL lost during merge: %q", remote.URL)
	}
	if remote.Headers["Authorization"] != "Bearer secret-token" {
		t.Fatalf("header was not expanded: %#v", remote.Headers)
	}
	if remote.Lifecycle != MCPLifecycleKeepAlive {
		t.Fatalf("lifecycle = %q", remote.Lifecycle)
	}
	if !remote.DirectTools.Contains("take_screenshot") {
		t.Fatalf("directTools override not parsed: %#v", remote.DirectTools)
	}

	local := cfg.Servers["local"]
	if local.Enabled {
		t.Fatalf("explicit disabled server should stay disabled")
	}
	if local.Command != filepath.Join(home, "bin", "server") {
		t.Fatalf("home expansion failed: %q", local.Command)
	}
	if local.Args[1] != filepath.Join(workspace, "root") {
		t.Fatalf("env expansion failed: %#v", local.Args)
	}
}

func TestMCPDefaultConfigPathsUseOriDirectory(t *testing.T) {
	home := t.TempDir()
	workspace := filepath.Join(home, "workspace")

	paths := DefaultMCPConfigPaths(home, workspace)
	want := []string{
		filepath.Join(home, ".ori", "mcp.json"),
		filepath.Join(workspace, ".ori", "mcp.json"),
	}
	if len(paths) != len(want) {
		t.Fatalf("paths length = %d", len(paths))
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("paths[%d] = %q; want %q", i, paths[i], want[i])
		}
	}
}

func TestMCPServerDescriptionInstructionsAreParsedAndInvalidateCache(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(t.TempDir(), "mcp.json")
	writeTestFile(t, path, `{
		"mcpServers": {
			"browser": {
				"command": "mcp-browser",
				"description": "Browser automation and page inspection",
				"instructions": "Use this server when a task needs screenshots or DOM inspection."
			}
		}
	}`)

	cfg, err := LoadMCPConfig(MCPConfigLoadOptions{
		Paths:   []string{path},
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("LoadMCPConfig: %v", err)
	}

	server := cfg.Servers["browser"]
	if server.Description != "Browser automation and page inspection" {
		t.Fatalf("description = %q", server.Description)
	}
	if server.Instructions != "Use this server when a task needs screenshots or DOM inspection." {
		t.Fatalf("instructions = %q", server.Instructions)
	}

	changed := server
	changed.Description = "Different purpose"
	if HashMCPServerConfig(server) == HashMCPServerConfig(changed) {
		t.Fatalf("description should participate in metadata cache invalidation")
	}
	changed = server
	changed.Instructions = "Different usage guidance"
	if HashMCPServerConfig(server) == HashMCPServerConfig(changed) {
		t.Fatalf("instructions should participate in metadata cache invalidation")
	}
}

func TestMCPMetadataCacheDoesNotPersistSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	cfg := MCPServerConfig{
		Name:    "remote",
		URL:     "https://example.test/mcp",
		Headers: map[string]string{"Authorization": "Bearer secret-token"},
		Env:     map[string]string{"PRIVATE_TOKEN": "secret-token"},
		Enabled: true,
	}
	cache := &MCPMetadataCache{Servers: map[string]MCPServerMetadata{
		"remote": {
			ConfigHash: HashMCPServerConfig(cfg),
			Tools:      []MCPToolMeta{{Name: "echo"}},
		},
	}}

	if err := cache.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(data), "secret-token") || strings.Contains(string(data), "Authorization") {
		t.Fatalf("cache persisted secret material: %s", string(data))
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestMCPFirstPageCacheRequiresRediscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	writeTestFile(t, path, `{"version":1,"servers":{"local":{"tools":[{"name":"first-page-only"}]}}}`)
	cache, err := LoadMCPMetadataCache(path)
	if err != nil || len(cache.Servers) != 0 {
		t.Fatalf("old catalog reused: %+v, %v", cache, err)
	}
}

func TestInlineMCPFromMainConfigPreservesCaseAndOverridesWorkspace(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	path := config.DefaultConfigPath(home)
	writeTestFile(t, path, `{"Tools":{"MCP":{"mcpServers":{"MyServer":{
        "env":{"API_TOKEN":"value"},"headers":{"X-Trace":"trace"},
        "enabledTools":["ListItems"],"toolTimeout":7
    }},"settings":{"idleTimeout":12}}}}`)
	writeTestFile(t, filepath.Join(workspace, ".ori", "mcp.json"), `{"mcpServers":{"MyServer":{"command":"example","toolTimeout":3}}}`)
	main, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMCPConfig(MCPConfigLoadOptions{HomeDir: home, Workspace: workspace, Inline: main.Tools.MCP})
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Servers["MyServer"]
	if len(cfg.Servers) != 1 || s.Command != "example" || s.ToolTimeout != 7 || s.Env["API_TOKEN"] != "value" || s.Headers["X-Trace"] != "trace" || len(s.EnabledTools) != 1 || s.EnabledTools[0] != "ListItems" || cfg.Settings.IdleTimeout != 12*time.Second {
		t.Fatalf("merged MCP config %+v, settings %+v", s, cfg.Settings)
	}
}
