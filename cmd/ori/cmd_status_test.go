package main

import (
	"slices"
	"testing"

	"ori/internal/config"
)

func TestConfiguredProvidersShowsEnvironmentAndNamedConnections(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "example")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	cfg := config.ProvidersConfig{
		Anthropic:   map[string]any{"api_key": "example"},
		Connections: map[string]config.Connection{"lab": {API: "chat", APIBase: "http://localhost/v1"}},
	}
	if got := configuredProviders(cfg); !slices.Equal(got, []string{"Anthropic", "OpenAI", "lab"}) {
		t.Fatalf("configured providers: %v", got)
	}
}
