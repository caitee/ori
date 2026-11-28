package main

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"ori/internal/config"

	"github.com/spf13/cobra"
)

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show ori status",
	RunE:  runStatus,
}

var statusConfigFlag string

func init() {
	statusCmd.Flags().StringVarP(&statusConfigFlag, "config", "c", "", "Config file path")
}

func runStatus(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load(statusConfigFlag)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	configPath := cfg.SourcePath
	workspace := cfg.Agents.Workspace

	fmt.Printf("%s ori Status\n\n", logo)

	// Config status
	if _, err := os.Stat(configPath); err == nil {
		fmt.Printf("Config: %s ✓\n", configPath)
	} else {
		fmt.Printf("Config: %s ✗ (not found)\n", configPath)
	}

	// Workspace status
	if _, err := os.Stat(workspace); err == nil {
		fmt.Printf("Workspace: %s ✓\n", workspace)
	} else {
		fmt.Printf("Workspace: %s ✗ (not found)\n", workspace)
	}

	fmt.Println()

	// Model info
	fmt.Printf("Model: %s\n", firstNonEmpty(cfg.Agents.Model, "provider default"))
	fmt.Printf("Provider: %s\n", firstNonEmpty(cfg.Agents.Provider, "auto"))
	for _, name := range configuredProviders(cfg.Providers) {
		fmt.Printf("%s: ✓ configured\n", name)
	}
	return nil
}

func configuredProviders(cfg config.ProvidersConfig) []string {
	var names []string
	for name, slot := range map[string]map[string]any{"OpenAI": cfg.OpenAI, "Anthropic": cfg.Anthropic, "OpenRouter": cfg.OpenRouter} {
		if config.ProviderAPIKey(slot, strings.ToUpper(name)+"_API_KEY") != "" {
			names = append(names, name)
		}
	}
	for name := range cfg.Connections {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
