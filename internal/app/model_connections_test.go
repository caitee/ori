package app

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"ori/internal/config"
)

func TestModelConnectionDefaults(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test")
	t.Setenv("ANTHROPIC_API_KEY", "test")
	t.Setenv("OPENROUTER_API_KEY", "test")
	cfg := &config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir()}, Providers: config.ProvidersConfig{
		Connections: map[string]config.Connection{"gateway": {API: "chat", APIBase: "http://localhost:1234/v1"}},
	}}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	for _, tt := range []struct {
		name, api, id, wantAPI, wantID string
		invalid                        bool
	}{
		{"openai", "", "", "chat", "gpt-4", false},
		{"openrouter", "", "", "chat", "anthropic/claude-opus-4-5", false},
		{"anthropic", "", "", "anthropic", "claude-opus-4-5", false},
		{"minimax", "", "", "", "", true},
		{"gateway", "", "alias", "chat", "alias", false},
		{"openai", "responses", "alias", "responses", "alias", false},
		{"gateway", "", "", "", "", true},
		{"gateway", "invalid", "alias", "", "", true},
		{"azure", "", "", "", "", true},
	} {
		cfg.Agents.Provider, cfg.Agents.API, cfg.Agents.Model = tt.name, tt.api, tt.id
		m, err := a.configuredModel(cfg.Agents)
		if (err != nil) != tt.invalid || m.API != tt.wantAPI || m.ID != tt.wantID {
			t.Errorf("%+v: model %+v, error %v", tt, m, err)
		}
	}
}

func TestSaveProviderAndProtocolTogether(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	original := fmt.Sprintf(`{"agents":{"workspace":%q,"provider":"MyLab","api":"responses","model":"m","context_window_tokens":32768,"max_tokens":1024},"providers":{"anthropic":{"api_key":"test"},"connections":{"MyLab":{"api":"chat","api_base":"http://localhost/v1"}}}}`, dir)
	writeManagementTestFile(t, path, original)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	if got := a.Dispatcher.Model(); got.Provider != "mylab" || got.API != "responses" || got.ContextWindow != 32768 {
		t.Fatalf("mixed-case connection resolved to %+v", got)
	}
	for _, invalid := range []map[string]string{
		{"agents.provider": "anthropic", "agents.api": "invalid"},
		{"agents.provider": "unknown", "agents.api": ""},
		{"agents.model": "", "agents.api": "chat"},
		{"agents.model": "changed", "agents.max_tokens": "invalid"},
	} {
		if _, err := a.Management.SaveConfigFields(invalid); err == nil {
			t.Fatalf("accepted %v", invalid)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != original || cfg.Agents.Provider != "MyLab" || cfg.Agents.Model != "m" || a.Dispatcher.Model().Provider != "mylab" {
			t.Fatalf("rejected edit changed disk, config or active model: %s %+v %+v", raw, cfg.Agents, a.Dispatcher.Model())
		}
	}
	if _, err := a.Management.SaveConfigFields(map[string]string{"agents.provider": "anthropic", "agents.api": ""}); err != nil {
		t.Fatal(err)
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Agents.Provider != "anthropic" || saved.Agents.API != "" || a.Dispatcher.Model().Provider != "anthropic" || a.Subagents.settings.Load().Model.Provider != "anthropic" {
		t.Fatalf("provider switch not fully applied: %+v %+v", saved.Agents, a.Dispatcher.Model())
	}
	if a.Dispatcher.Model().ContextWindow != 32768 || a.Subagents.settings.Load().Model.ContextWindow != 32768 {
		t.Fatal("provider switch lost the configured context window")
	}
}

func TestRemovedProviderNamesCanBeUsedForCustomConnections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeManagementTestFile(t, path, fmt.Sprintf(`{
		"agents":{"workspace":%q},
		"providers":{
			"azure":{"api_key":"old-key"},
			"minimax":{"api_key":"old-key"},
			"connections":{"azure":{"api":"chat","api_base":"https://example.test/v1"}}
		}
	}`, dir))
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	if _, err := a.LLMRegistry.Get("minimax"); err == nil {
		t.Fatal("obsolete configuration registered a built-in provider")
	}
	model, err := a.configuredModel(config.AgentDefaults{Provider: "azure", Model: "my-model"})
	if err != nil || model.API != "chat" || model.ID != "my-model" {
		t.Fatalf("custom connection resolved to %+v, error %v", model, err)
	}
}

func TestAutoProviderPicksAlphabetically(t *testing.T) {
	a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	for _, name := range []string{"zeta", "beta", "alpha"} {
		a.LLMRegistry.Register(name, nil, "test")
	}
	for _, selector := range []string{"auto", "", "beta"} {
		want := "alpha"
		if selector == "beta" {
			want = "beta"
		}
		got, err := a.defaultProviderName(selector)
		if got != want || err != nil {
			t.Fatalf("selector %q: got %q, %v", selector, got, err)
		}
	}
}
