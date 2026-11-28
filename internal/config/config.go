package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/mitchellh/mapstructure"
	"github.com/spf13/viper"
)

// DefaultGatewayPort is the listening port used by a new Ori gateway.
const DefaultGatewayPort = 18790

var loadedConfig atomic.Pointer[Config]

// Load reads the selected config and resolves the workspace used by all entry points.
func Load(configPath string) (*Config, error) {
	cfg, err := readConfig(configPath)
	if err == nil {
		loadedConfig.Store(cfg)
	}
	return cfg, err
}

func readConfig(configPath string) (*Config, error) {
	home, err := os.UserHomeDir()
	if err != nil && configPath == "" {
		return nil, err
	}
	useDefault := configPath == ""
	if useDefault {
		configPath = DefaultConfigPath(home)
	}

	v := viper.New()
	v.SetEnvPrefix("ORI")
	v.AutomaticEnv()
	cfg := &Config{SourcePath: configPath, Gateway: GatewayConfig{Port: DefaultGatewayPort}}
	data, err := os.ReadFile(configPath)
	if useDefault && os.IsNotExist(err) {
		// Keep discovering older JSON files such as ~/.ori/config (no extension).
		v.AddConfigPath(filepath.Dir(configPath))
		v.SetConfigName("config")
		v.SetConfigType("json")
		if err = v.ReadInConfig(); err == nil {
			cfg.SourcePath = v.ConfigFileUsed()
			data, err = os.ReadFile(cfg.SourcePath)
		} else if _, missing := err.(viper.ConfigFileNotFoundError); missing {
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", cfg.SourcePath, err)
	}
	if data != nil {
		v.SetConfigFile(cfg.SourcePath)
		if !useDefault {
			format := strings.TrimPrefix(strings.ToLower(filepath.Ext(configPath)), ".")
			if !slices.Contains(viper.SupportedExts, format) {
				return nil, viper.UnsupportedConfigError(format)
			}
		}
		if err := v.ReadConfig(bytes.NewReader(data)); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", cfg.SourcePath, err)
		}
		// Older onboard files used Go field names such as MaxToolIterations.
		if err := v.Unmarshal(cfg, func(d *mapstructure.DecoderConfig) {
			d.MatchName = func(key, field string) bool {
				return strings.EqualFold(key, field) || strings.EqualFold(key, strings.ReplaceAll(field, "_", ""))
			}
		}); err != nil {
			return nil, fmt.Errorf("decode config %s: %w", cfg.SourcePath, err)
		}
		if len(cfg.Tools.MCP) > 0 && strings.EqualFold(filepath.Ext(configPath), ".json") {
			// Viper lowercases map keys. MCP server names, environment variables
			// and camelCase protocol fields must retain their original spelling.
			var inline struct{ Tools struct{ MCP map[string]any } }
			if err := json.Unmarshal(data, &inline); err != nil {
				return nil, fmt.Errorf("decode inline MCP config: %w", err)
			}
			cfg.Tools.MCP = inline.Tools.MCP
		}
	}
	return cfg, cfg.ResolveWorkspace()
}

// ResolveWorkspace fills the workspace default for both file and programmatic configuration.
func (cfg *Config) ResolveWorkspace() error {
	if cfg.Agents.Workspace != "" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfg.Agents.Workspace = DefaultWorkspace(home)
	return nil
}

// ModelFor resolves the model after an automatic provider selection.
func (a AgentDefaults) ModelFor(provider string, p ProvidersConfig) (string, error) {
	if a.Model != "" {
		return a.Model, nil
	}
	if _, custom := p.Connections[provider]; custom {
		return "", fmt.Errorf("agents.model is required for connection %q", provider)
	}
	switch provider {
	case "anthropic":
		return "claude-opus-4-5", nil
	case "openrouter":
		return "anthropic/claude-opus-4-5", nil
	default:
		return "gpt-4", nil
	}
}

// Get returns the last successfully loaded config.
func Get() *Config {
	return loadedConfig.Load()
}

// ProviderAPIKey reads a provider's configured API key, then its environment fallback.
func ProviderAPIKey(slot map[string]any, envName string) string {
	if key, _ := slot["api_key"].(string); key != "" {
		return key
	}
	return os.Getenv(envName)
}
