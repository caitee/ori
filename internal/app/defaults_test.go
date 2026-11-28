package app_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ori/internal/app"
	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/llm/protocol"
	"ori/internal/tools/mcp"
)

func TestProvidersRegisterDirectlyToLLMRegistry(t *testing.T) {
	for _, tt := range []struct{ name, key, api string }{
		{"openai", "OPENAI_API_KEY", protocol.Chat},
		{"anthropic", "ANTHROPIC_API_KEY", protocol.Anthropic},
		{"openrouter", "OPENROUTER_API_KEY", protocol.Chat},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.key, "test-key")
			a, err := app.New(&config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir()}})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Stop()
			provider, err := a.LLMRegistry.Get(tt.name)
			if err != nil {
				t.Fatal(err)
			}
			client, ok := provider.(*protocol.Client)
			if !ok || client.API() != tt.api {
				t.Fatalf("registered %T for %s, want a %s client", provider, tt.name, tt.api)
			}
		})
	}
}

func TestMCPRegistersProxyAndCachedDirectTools(t *testing.T) {

	tmp := t.TempDir()
	cachePath := filepath.Join(tmp, "mcp-cache.json")
	serverCfg := mcp.MCPServerConfig{
		Name:      "alpha",
		Command:   "server",
		Enabled:   true,
		Lifecycle: mcp.MCPLifecycleLazy,
		Env:       map[string]string{},
		Headers:   map[string]string{},
	}
	cache := mcp.MCPMetadataCache{
		Servers: map[string]mcp.MCPServerMetadata{
			"alpha": {
				ConfigHash: mcp.HashMCPServerConfig(serverCfg),
				Tools: []mcp.MCPToolMeta{{
					Name:        "echo",
					Description: "echo input",
					InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
				}},
			},
		},
	}
	if err := cache.Save(cachePath); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Agents: config.AgentDefaults{
			Workspace: tmp,
			Provider:  "openai",
			Model:     "test-model",
		},
		Tools: config.ToolsConfig{
			MCP: map[string]any{
				"settings": map[string]any{
					"cachePath":   cachePath,
					"directTools": true,
				},
				"mcpServers": map[string]any{
					"alpha": map[string]any{
						"command": "server",
					},
				},
			},
		},
	}
	a, err := app.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Stop()

	if !a.ToolRegistry.Has("mcp") {
		t.Fatalf("expected mcp proxy tool to be registered")
	}
	if !a.ToolRegistry.Has("mcp_alpha_echo") {
		t.Fatalf("expected cached direct MCP tool to be registered")
	}
}

func TestWebToolUsesConfiguredSearchConfig(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("q") != "fixture" {
			t.Errorf("unexpected search request %s", r.URL)
		}
		fmt.Fprint(w, `{"results":[{"title":"included","url":"https://example.test/a"},{"title":"excluded","url":"https://example.test/b"}]}`)
	}))
	defer server.Close()

	cfg := &config.Config{
		Agents: config.AgentDefaults{
			Workspace: tmp,
			Provider:  "openai",
			Model:     "test-model",
		},
		Tools: config.ToolsConfig{
			Web: config.WebConfig{
				SearchProvider:   "searxng",
				SearchAPIKey:     "search-secret",
				SearchBaseURL:    server.URL,
				SearchMaxResults: 1,
			},
		},
	}
	a, err := app.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Stop()

	result, err := a.ToolRegistry.Execute(ctx, "web", "search-1", map[string]any{"action": "search", "query": "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("unexpected web result: %+v", result)
	}
	part, ok := result.Content[0].(llm.TextContent)
	if !ok || !strings.Contains(part.Text, "included") || strings.Contains(part.Text, "excluded") {
		t.Fatalf("unexpected search content: %+v", part)
	}
}
