package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ori/internal/app"
	"ori/internal/config"

	tea "github.com/charmbracelet/bubbletea"
)

func TestWizardProviderMenu(t *testing.T) {
	m := &wizardModel{state: stateProviderMenu}
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	for i, name := range []string{"OpenAI", "Anthropic", "OpenRouter"} {
		m.cursor = i + 1
		m.Update(enter)
		if m.state != stateEditField || m.editFieldName != name {
			t.Fatalf("choice %d opened %q in state %v", i, m.editFieldName, m.state)
		}
		m.textInput.SetValue("test-key")
		m.Update(enter)
		if m.state != stateProviderMenu || m.getProviderAPIKey(name) != "test-key" || m.cfg.Agents.Provider != strings.ToLower(name) {
			t.Fatalf("failed to save %s", name)
		}
	}
	m.cursor = 4
	m.Update(enter)
	if m.state != stateMainMenu {
		t.Fatal("expected Back after the three built-in providers")
	}
}

func TestSaveWizardPreservesResponsesConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	// Older versions of onboard used capitalized section names.
	original := `{"Agents":{"provider":"lab","api":"responses","workspace":"work"},"Providers":{"connections":{"lab":{"api":"chat","api_base":"https://example.test/v1","responses_store":true,"custom":"keep"}}},"unknown":true}`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	before := wizardFields(cfg)
	cfg.Agents.Model = "updated"
	if err := saveConfig(cfg, path, before); err != nil {
		t.Fatal(err)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Agents.API != "responses" || got.Agents.Model != "updated" || got.Agents.Workspace != "work" || !got.Providers.Connections["lab"].ResponsesStore {
		t.Fatalf("config after save: %+v", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields struct {
		Unknown   bool
		Providers struct {
			Connections map[string]struct{ Custom string }
		}
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	var sections map[string]any
	if err := json.Unmarshal(raw, &sections); err != nil {
		t.Fatal(err)
	}
	if _, ok := sections["gateway"]; ok {
		t.Fatal("wizard added an untouched section")
	}
	if !fields.Unknown || fields.Providers.Connections["lab"].Custom != "keep" {
		t.Fatal("lost fields outside the wizard")
	}
}

func TestOnboardDefaultLimitsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldWorkspace, oldWizard := onboardConfigFlag, onboardWorkspaceFlag, onboardWizardFlag
	t.Cleanup(func() { onboardConfigFlag, onboardWorkspaceFlag, onboardWizardFlag = oldPath, oldWorkspace, oldWizard })
	onboardConfigFlag, onboardWorkspaceFlag, onboardWizardFlag = filepath.Join(dir, "config.json"), dir, false
	runOnboard(nil, nil)
	cfg, err := config.Load(onboardConfigFlag)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agents.MaxTokens != 8192 || cfg.Agents.MaxToolIterations != 40 || cfg.Agents.Workspace != dir {
		t.Fatalf("default settings did not survive onboarding: %+v", cfg)
	}
	raw, err := os.ReadFile(onboardConfigFlag)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(onboardConfigFlag); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("config must be owner-only")
	}
	for _, section := range []string{"providers", "plugins", "tools", "skills", "channels"} {
		if _, exists := fields[section]; exists {
			t.Errorf("unexpected empty section %q", section)
		}
	}
	if cfg.Agents.Model != "" || cfg.Tools.Web.SearchProvider != "" {
		t.Fatal("onboard should use provider and web tool defaults")
	}
	if fields["agents"]["max_tool_iterations"] != float64(40) || fields["agents"]["max_tokens"] != float64(8192) {
		t.Fatalf("onboard wrote noncanonical keys: %s", raw)
	}
}

func TestWizardCustomConnection(t *testing.T) {
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	for i, api := range []string{"chat", "responses", "anthropic"} {
		t.Run(api, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(`{"agents":{"provider":"openai","api":"responses","model":"old"},"providers":{"connections":{"custom":{"api":"chat","api_base":"https://existing.test/v1","keep":true}}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			before := wizardFields(cfg)
			m := &wizardModel{cfg: *cfg}
			m.Update(enter)
			m.Update(enter)
			if m.state != stateConnectionProtocol {
				t.Fatal("expected protocol selection first")
			}
			for range i {
				m.Update(tea.KeyMsg{Type: tea.KeyDown})
			}
			m.Update(enter)
			m.textInput.SetValue("invalid")
			m.Update(enter)
			if m.state != stateConnectionAddress || m.inputError == "" {
				t.Fatal("accepted invalid URL")
			}
			m.textInput.SetValue("https://example.test/v1/")
			m.Update(enter)
			if m.state != stateConnectionKey {
				t.Fatal("expected API key after URL")
			}
			key := "secret-test-key"
			if api == "chat" {
				key = ""
			}
			m.textInput.SetValue(key)
			if key != "" && strings.Contains(m.View(), key) {
				t.Fatal("API key displayed in clear text")
			}
			m.Update(enter)
			m.Update(enter)
			if m.state != stateConnectionModel || m.inputError == "" {
				t.Fatal("accepted missing model")
			}
			m.textInput.SetValue("model-id")
			m.Update(enter)
			m.Update(enter)
			if !m.saved {
				t.Fatal("Save and Exit did not complete")
			}
			if err := saveConfig(&m.cfg, path, before); err != nil {
				t.Fatal(err)
			}
			got, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Agents.Provider != "custom-2" || got.Agents.API != "" || got.Agents.Model != "model-id" {
				t.Fatal("connection or model not selected")
			}
			conn := got.Providers.Connections[got.Agents.Provider]
			if conn.API != api || conn.APIBase != "https://example.test/v1" || conn.APIKey != key || got.Providers.Connections["custom"].APIBase != "https://existing.test/v1" {
				t.Fatal("incorrect saved connection")
			}
		})
	}
}

func TestWizardCancelConnectionEdit(t *testing.T) {
	cfg := getDefaultConfig()
	cfg.Providers.Connections = map[string]config.Connection{"lab": {API: "responses", APIBase: "https://original.test/v1", APIKey: "original-key", ResponsesStore: true}}
	cfg.Agents.Provider, cfg.Agents.Model = "lab", "original-model"
	m := &wizardModel{cfg: cfg, state: stateProviderMenu, cursor: 4}
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	m.Update(enter)
	m.Update(enter)
	if m.connection.conn.API != "responses" || m.textInput.Value() != "https://original.test/v1" {
		t.Fatal("existing connection was not loaded")
	}
	m.textInput.SetValue("https://different.test/v1")
	m.Update(enter)
	if m.textInput.Value() != "" {
		t.Fatal("copied existing credential to a new endpoint")
	}
	m.Update(enter)
	if m.textInput.Value() != "original-model" {
		t.Fatal("lost active connection model during edit")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEscape})
	conn := m.cfg.Providers.Connections["lab"]
	if m.state != stateProviderMenu || conn.APIKey != "original-key" || conn.APIBase != "https://original.test/v1" || !conn.ResponsesStore {
		t.Fatal("cancelled edit changed existing connection")
	}
}

func TestWizardConcurrentSave(t *testing.T) {
	for _, conflict := range []bool{true, false} {
		name := "independent fields"
		if conflict {
			name = "same connection"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(`{"agents":{"provider":"lab","model":"m"},"providers":{"connections":{"lab":{"api":"chat","api_base":"https://a.test","api_key":"first"}}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			results := make(chan error, 2)
			for i := 0; i < 2; i++ {
				cfg, err := config.Load(path)
				if err != nil {
					t.Fatal(err)
				}
				before := wizardFields(cfg)
				conn := cfg.Providers.Connections["lab"]
				switch {
				case i == 0:
					conn.APIBase = "https://b.test"
					conn.APIKey = ""
				case conflict:
					conn.APIKey = "replacement-for-a"
				default:
					cfg.Gateway.Port = 8765
				}
				cfg.Providers.Connections["lab"] = conn
				go func() { <-release; results <- saveConfig(cfg, path, before) }()
			}
			close(release)
			failures := 0
			for range 2 {
				if err := <-results; err != nil {
					if !strings.Contains(err.Error(), "reopen the wizard") {
						t.Fatal(err)
					}
					failures++
				}
			}
			got, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			conn := got.Providers.Connections["lab"]
			if conflict {
				if failures != 1 {
					t.Fatalf("expected one conflict, got %d", failures)
				}
				rotated := conn.APIBase == "https://a.test" && conn.APIKey == "replacement-for-a"
				moved := conn.APIBase == "https://b.test" && conn.APIKey == ""
				if !rotated && !moved {
					t.Fatal("saved endpoint and key belong to different edits")
				}
			} else if failures != 0 || got.Gateway.Port != 8765 || conn.APIBase != "https://b.test" || conn.APIKey != "" {
				t.Fatal("lost an independent edit")
			}
		})
	}
}

func TestWizardPresetKeyChanges(t *testing.T) {
	for _, env := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(env, "")
	}
	for _, tc := range []struct{ name, active, key, want, model, api string }{
		{"rotate effective auto", "auto", "replacement", "openai", "chosen", "responses"},
		{"clear inactive", "lab", "", "lab", "chosen", "responses"},
		{"clear active", "openai", "", "openai", "chosen", "responses"},
		{"activate different", "lab", "replacement", "openai", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := wizardModel{state: stateProviderMenu, cursor: 1, cfg: config.Config{
				Agents:    config.AgentDefaults{Provider: tc.active, Model: "chosen", API: "responses"},
				Providers: config.ProvidersConfig{OpenAI: map[string]any{"api_key": "saved"}},
			}}
			if tc.active == "lab" {
				m.cfg.Providers.Connections = map[string]config.Connection{"lab": {API: "chat", APIBase: "https://lab.test"}}
			}
			enter := tea.KeyMsg{Type: tea.KeyEnter}
			m.Update(enter)
			m.textInput.SetValue(tc.key)
			m.Update(enter)
			if m.state != stateProviderMenu || m.cfg.Agents.Provider != tc.want || m.cfg.Agents.Model != tc.model || m.cfg.Agents.API != tc.api || m.getProviderAPIKey("OpenAI") != tc.key {
				t.Fatalf("incorrect preset selection: %+v", m.cfg.Agents)
			}
		})
	}
}

func TestWizardEditYAMLConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const source = `# user settings
agents: {provider: lab, model: model-a, api: responses}
providers:
  connections:
    lab:
      api: chat
      api_base: https://old.test/v1
      api_key: first
      responses_web_search: true
      responses_store: true
      responses_vector_store_ids: [vs-private]
      custom_field: keep-me
`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	edit := func(address, key string, protocolIndex int) *config.Config {
		t.Helper()
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		before := wizardFields(cfg)
		m := wizardModel{cfg: *cfg, state: stateProviderMenu, cursor: 4}
		enter := tea.KeyMsg{Type: tea.KeyEnter}
		m.Update(enter)
		if m.state != stateConnectionProtocol || m.cursor != 0 {
			t.Fatal("wizard must show the connection default")
		}
		m.cursor = protocolIndex
		m.Update(enter)
		m.textInput.SetValue(address)
		m.Update(enter)
		if address != cfg.Providers.Connections["lab"].APIBase && m.textInput.Value() != "" {
			t.Fatal("retained key for new endpoint")
		}
		m.textInput.SetValue(key)
		m.Update(enter)
		if address == cfg.Providers.Connections["lab"].APIBase && key != cfg.Providers.Connections["lab"].APIKey {
			if m.state != stateConnectionAccount {
				t.Fatal("expected account choice")
			}
			m.Update(tea.KeyMsg{Type: tea.KeyDown})
			m.Update(enter)
		}
		m.Update(enter)
		if err := saveConfig(&m.cfg, path, before); err != nil {
			t.Fatal(err)
		}
		cfg, err = config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := edit("https://old.test/v1", "rotated", 0)
	conn := cfg.Providers.Connections["lab"]
	if conn.API != "chat" || cfg.Agents.API != "responses" || !conn.ResponsesStore || conn.APIKey != "rotated" || len(conn.ResponsesVectorStoreIDs) != 1 {
		t.Fatal("key rotation changed protocol override or hosted settings")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string
			Store *bool
			Tools []struct{ Type string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer new-key" || body.Model != "model-a" || body.Store == nil || *body.Store {
			t.Error("request did not use the saved endpoint, credentials, model and storage policy")
		}
		for _, tool := range body.Tools {
			if tool.Type == "web_search" || tool.Type == "file_search" {
				t.Errorf("inherited hosted tool: %s", tool.Type)
			}
		}
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`+"\n\n")
	}))
	defer server.Close()
	cfg = edit(server.URL+"/v1", "new-key", 1)
	conn = cfg.Providers.Connections["lab"]
	if conn.API != "responses" || cfg.Agents.API != "" || cfg.Agents.Model != "model-a" || conn.APIKey != "new-key" || conn.APIBase != server.URL+"/v1" || conn.ResponsesStore || conn.ResponsesWebSearch || len(conn.ResponsesVectorStoreIDs) != 0 {
		t.Fatal("endpoint switch retained stale settings")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "# user settings") || !strings.Contains(string(raw), "keep-me") || strings.Contains(string(raw), "vs-private") {
		t.Fatal("YAML did not round-trip cleanly")
	}
	cfg.Agents.Workspace = t.TempDir()
	application, err := app.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := application.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer application.Stop()
	reply, err := application.Dispatcher.ProcessDirect(t.Context(), "test", "cli:test", "cli", "test")
	if err != nil || reply == nil || reply.Content != "ok" {
		t.Fatalf("unexpected reply %v, error %v", reply, err)
	}

}

func TestWizardConcurrentSavesWithYAMLMerge(t *testing.T) {
	for _, moveFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("move-first=%t", moveFirst), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			source := `providers:
  connections:
    first: &shared {api: chat, api_base: https://one.test, api_key: first-key}
    second: {<<: *shared, api_key: second-key}
`
			if err := os.WriteFile(path, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			// Both wizards take their snapshots before either commits.
			draft := func(name, base, key string) func() error {
				cfg, err := config.Load(path)
				if err != nil {
					t.Fatal(err)
				}
				before := wizardFields(cfg)
				conn := cfg.Providers.Connections[name]
				conn.APIBase, conn.APIKey = base, key
				cfg.Providers.Connections[name] = conn
				return func() error { return saveConfig(cfg, path, before) }
			}
			move := draft("first", "https://moved.test", "moved-key")
			rotate := draft("second", "https://one.test", "rotated-for-one")
			saves := []func() error{rotate, move}
			if moveFirst {
				saves = []func() error{move, rotate}
			}
			for _, save := range saves {
				if err := save(); err != nil {
					t.Fatal(err)
				}
			}
			got, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			a, b := got.Providers.Connections["first"], got.Providers.Connections["second"]
			if a.APIBase != "https://moved.test" || a.APIKey != "moved-key" || b.APIBase != "https://one.test" || b.APIKey != "rotated-for-one" || b.API != "chat" {
				t.Fatal("concurrent edits mixed connection settings")
			}
		})
	}
}

func TestWizardClearAutoKey(t *testing.T) {
	for _, env := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(env, "")
	}
	for _, tc := range []struct {
		name, fallback, want, model, api string
		openAI                           bool
	}{
		{"next preset", "", "openai", "", "", true},
		{"empty registry", "", "", "", "", false},
		{"environment still enables current preset", "env-key", "anthropic", "selected-model", "anthropic", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", tc.fallback)
			m := wizardModel{state: stateProviderMenu, cursor: 2, cfg: config.Config{
				Agents:    config.AgentDefaults{Provider: "auto", Model: "selected-model", API: "anthropic"},
				Providers: config.ProvidersConfig{Anthropic: map[string]any{"api_key": "old"}},
			}}
			if tc.openAI {
				m.cfg.Providers.OpenAI = map[string]any{"api_key": "other"}
			}
			enter := tea.KeyMsg{Type: tea.KeyEnter}
			m.Update(enter)
			m.textInput.SetValue("")
			m.Update(enter)
			if m.getProviderAPIKey("Anthropic") != "" || m.effectiveConnection() != tc.want || m.cfg.Agents.Provider != "auto" || m.cfg.Agents.API != tc.api || m.cfg.Agents.Model != tc.model {
				t.Fatalf("wrong selection after clearing key: %+v", m.cfg.Agents)
			}
		})
	}
}

func TestWizardSwitchGatewayAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	source := `{"agents":{"provider":"lab","api":"responses","model":"m"},"providers":{"connections":{"lab":{"api":"chat","api_base":"https://gateway.test/v1","api_key":"first","responses_store":true,"responses_web_search":true,"responses_vector_store_ids":["vs-first"]}}}}`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	before := wizardFields(cfg)
	m := wizardModel{cfg: *cfg, state: stateProviderMenu, cursor: 4}
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	m.Update(enter)
	m.Update(enter)
	m.Update(enter)
	m.textInput.SetValue("second")
	m.Update(enter)
	if m.state != stateConnectionAccount || m.cursor != 0 {
		t.Fatal("expected different account by default")
	}
	m.Update(enter)
	m.Update(enter)
	if err := saveConfig(&m.cfg, path, before); err != nil {
		t.Fatal(err)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	conn := got.Providers.Connections["lab"]
	if conn.APIKey != "second" || conn.APIBase != "https://gateway.test/v1" || conn.API != "chat" || conn.ResponsesStore || conn.ResponsesWebSearch || len(conn.ResponsesVectorStoreIDs) != 0 || got.Agents.API != "" {
		t.Fatal("settings from the first account survived switching keys")
	}
}
