package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDefaultsToOriConfigDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	oriDir := filepath.Join(home, ".ori")
	if err := os.MkdirAll(oriDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(oriDir, "config.json"), []byte(`{
		"agents": {"model": "from-ori", "provider": "openai"}
	}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Agents.Model != "from-ori" {
		t.Fatalf("model = %q; want from-ori", cfg.Agents.Model)
	}
}

func TestLoadIgnoresNonOriConfigDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	otherDir := filepath.Join(home, ".not-ori")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "config.json"), []byte(`{
		"agents": {"model": "from-other", "provider": "openai"}
	}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Agents.Model == "from-other" {
		t.Fatalf("loaded config from non-.ori directory")
	}
}

func TestLoadWebToolSearchConfig(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{
		"tools": {
			"web": {
				"search_provider": "searxng",
				"search_api_key": "secret",
				"search_base_url": "https://search.example.test",
				"search_max_results": 7
			}
		}
	}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Tools.Web.SearchProvider != "searxng" {
		t.Fatalf("SearchProvider = %q; want searxng", cfg.Tools.Web.SearchProvider)
	}
	if cfg.Tools.Web.SearchAPIKey != "secret" {
		t.Fatalf("SearchAPIKey = %q; want secret", cfg.Tools.Web.SearchAPIKey)
	}
	if cfg.Tools.Web.SearchBaseURL != "https://search.example.test" {
		t.Fatalf("SearchBaseURL = %q; want https://search.example.test", cfg.Tools.Web.SearchBaseURL)
	}
	if cfg.Tools.Web.SearchMaxResults != 7 {
		t.Fatalf("SearchMaxResults = %d; want 7", cfg.Tools.Web.SearchMaxResults)
	}
}

func TestLegacyOnboardLimitsAndCanonicalOverrides(t *testing.T) {
	for _, tc := range []struct {
		name, agents   string
		tokens, rounds int
	}{
		{"legacy", `"MaxTokens":8192,"MaxToolIterations":40`, 8192, 40},
		{"canonical wins", `"MaxTokens":8192,"max_tokens":37,"MaxToolIterations":40,"max_tool_iterations":0`, 37, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(`{"Agents":{`+tc.agents+`}}`), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Agents.MaxTokens != tc.tokens || cfg.Agents.MaxToolIterations != tc.rounds {
				t.Fatalf("loaded limits = %+v", cfg.Agents)
			}
		})
	}
}

func TestLoadWorkspaceForBothEntryPoints(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := DefaultConfigPath(home)
	for _, tc := range []struct{ name, content, workspace string }{
		{"no file", "", DefaultWorkspace(home)},
		{"default workspace", "{}", DefaultWorkspace(home)},
		{"configured workspace", `{"agents":{"workspace":"./local"}}`, "./local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.content != "" {
				writeConfigTestFile(t, path, tc.content)
			}
			cfg, err := Load("")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Agents.Workspace != tc.workspace || cfg.SourcePath != path {
				t.Fatalf("workspace %q, source %q", cfg.Agents.Workspace, cfg.SourcePath)
			}
		})
	}
}

func TestLoadLegacyExtensionlessConfigAndGatewayPort(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	legacy := filepath.Join(home, ".ori", "config")
	writeConfigTestFile(t, legacy, `{"agents":{"model":"legacy"}}`)
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SourcePath != legacy || cfg.Agents.Model != "legacy" || cfg.Gateway.Port != DefaultGatewayPort {
		t.Fatalf("source %q, model %q, port %d", cfg.SourcePath, cfg.Agents.Model, cfg.Gateway.Port)
	}
	path := DefaultConfigPath(home)
	writeConfigTestFile(t, path, `{"gateway":{"port":4567}}`)
	cfg, err = Load("")
	if err != nil || cfg.SourcePath != path || cfg.Gateway.Port != 4567 {
		t.Fatalf("explicit gateway config: %+v, %v", cfg, err)
	}
}

func TestLoadRejectsUnsupportedExplicitFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.invalid")
	writeConfigTestFile(t, path, "{}")
	if _, err := Load(path); err == nil {
		t.Fatal("unsupported config format was silently accepted")
	}
}

func TestChannelConfigPrecedesEnvironment(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "from-env")
	t.Setenv("DISCORD_BOT_TOKEN", "discord-env")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"channels":{"telegram":{"token":"from-file","allow_from":["alice"]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	effective := cfg.Channels.Resolved()
	if effective.Telegram.Token != "from-file" || len(effective.Telegram.AllowFrom) != 1 || effective.Telegram.AllowFrom[0] != "alice" || effective.Discord.Token != "discord-env" || cfg.Channels.Discord.Token != "" {
		t.Fatal("incorrect channel configuration precedence")
	}
}
