package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/term"
	"gopkg.in/yaml.v3"

	"ori/internal/config"

	"github.com/spf13/cobra"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

var onboardCmd = &cobra.Command{
	Use:   "onboard",
	Short: "Initialize ori configuration and workspace",
	Run:   runOnboard,
}

var onboardWizardFlag bool
var onboardWorkspaceFlag string
var onboardConfigFlag string

func init() {
	onboardCmd.Flags().BoolVarP(&onboardWizardFlag, "wizard", "w", false, "Use interactive configuration wizard")
	onboardCmd.Flags().StringVarP(&onboardWorkspaceFlag, "workspace", "", "", "Workspace directory")
	onboardCmd.Flags().StringVarP(&onboardConfigFlag, "config", "c", "", "Path to config file")
}

func runOnboard(cmd *cobra.Command, args []string) {
	configPath := onboardConfigFlag
	if configPath == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting home directory: %v\n", err)
			os.Exit(1)
		}
		configPath = config.DefaultConfigPath(homeDir)
	}

	configDir := filepath.Dir(configPath)
	if err := os.MkdirAll(configDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating config directory: %v\n", err)
		os.Exit(1)
	}

	cfg := getDefaultConfig()
	cfg.Agents.Workspace = onboardWorkspaceFlag
	interactive := onboardWizardFlag
	if cmd != nil && !cmd.Flags().Changed("wizard") {
		interactive = term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	}
	if interactive {
		selected, saved, err := RunWizard(configPath, onboardWorkspaceFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error running wizard: %v\n", err)
			os.Exit(1)
		}
		if !saved {
			fmt.Println("Wizard cancelled.")
			return
		}
		cfg = *selected
	} else if err := createConfig(configPath, &cfg); os.IsExist(err) {
		fmt.Printf("Config already exists at %s\n", configPath)
		fmt.Println("Use --wizard to edit it.")
		return
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating config: %v\n", err)
		os.Exit(1)
	}

	// Create workspace directory
	workspace := cfg.Agents.Workspace
	if workspace == "" {
		homeDir, _ := os.UserHomeDir()
		workspace = config.DefaultWorkspace(homeDir)
	}
	if err := os.MkdirAll(workspace, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating workspace: %v\n", err)
		os.Exit(1)
	}

	fmt.Println()
	fmt.Printf("Configuration saved to %s\n", configPath)
	fmt.Printf("Workspace: %s\n", workspace)
	fmt.Println()
	if len(configuredProviders(cfg.Providers)) == 0 {
		fmt.Printf("Configure a provider in %s or run ori onboard --wizard.\n", configPath)
	}
	fmt.Println("Start a chat with ori agent.")
}

// Wizard state
type wizardState int

const (
	stateMainMenu wizardState = iota
	stateProviderMenu
	stateConnectionProtocol
	stateConnectionAddress
	stateConnectionKey
	stateConnectionAccount
	stateConnectionModel
	stateAgentSettings
	stateGatewaySettings
	stateToolsSettings
	stateEditField
	stateViewSummary
)

var (
	// Styles
	titleStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("63")).
			Bold(true)

	selectedStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("46")).
			Bold(true)

	dimmedStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("240"))

	headerStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("63")).
			Bold(true).
			Underline(true)

	fieldStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("75"))

	valueStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("252"))

	warningStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("226"))
)

type wizardModel struct {
	cfg           config.Config
	connection    wizardConnection
	inputError    string
	state         wizardState
	cursor        int
	fieldCursor   int
	editValue     string
	editFieldName string
	textInput     textinput.Model
	quitting      bool
	saved         bool
}

func (m *wizardModel) Init() tea.Cmd {
	return nil
}

func (m *wizardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.handleKey(msg)
	default:
		switch m.state {
		case stateEditField, stateConnectionAddress, stateConnectionKey, stateConnectionModel:
			var cmd tea.Cmd
			m.textInput, cmd = m.textInput.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *wizardModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch m.state {
	case stateMainMenu:
		return m.handleMainMenu(msg)
	case stateConnectionAccount:
		return m.handleConnectionAccount(msg)
	case stateProviderMenu, stateConnectionProtocol:
		return m.handleConnectionMenu(msg)
	case stateConnectionAddress, stateConnectionKey, stateConnectionModel:
		return m.handleConnectionField(msg)
	case stateAgentSettings:
		return m.handleAgentSettings(msg)
	case stateGatewaySettings:
		return m.handleGatewaySettings(msg)
	case stateToolsSettings:
		return m.handleToolsSettings(msg)
	case stateEditField:
		return m.handleEditField(msg)
	case stateViewSummary:
		return m.handleViewSummary(msg)
	}
	return m, nil
}

func (m *wizardModel) handleMainMenu(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	choices := []string{
		"[P] LLM Provider",
		"[A] Agent Settings",
		"[G] Gateway",
		"[T] Tools",
		"[V] View Configuration",
		"[S] Save and Exit",
		"[X] Exit Without Saving",
	}

	switch msg.String() {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(choices)-1 {
			m.cursor++
		}
	case "enter", " ":
		switch m.cursor {
		case 0:
			m.state = stateProviderMenu
			m.cursor = 0
		case 1:
			m.state = stateAgentSettings
			m.cursor = 0
		case 2:
			m.state = stateGatewaySettings
			m.cursor = 0
		case 3:
			m.state = stateToolsSettings
			m.cursor = 0
		case 4:
			// View configuration summary
			m.state = stateViewSummary
			m.cursor = 0
		case 5:
			m.saved = true
			return m, tea.Quit
		case 6:
			return m, tea.Quit
		}
	case "ctrl+c", "q":
		return m, tea.Quit
	}
	return m, nil
}

func wizardProviderNames() []string {
	return []string{"OpenAI", "Anthropic", "OpenRouter"}
}

func (m *wizardModel) handleAgentSettings(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	choices := []string{
		"Model",
		"Temperature",
		"Max Tokens",
		"Context Window Tokens",
		"Max Tool Iterations",
		"<- Back",
	}

	switch msg.String() {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(choices)-1 {
			m.cursor++
		}
	case "enter", " ":
		if m.cursor == len(choices)-1 {
			m.state = stateMainMenu
			m.cursor = 0
		} else {
			m.editFieldName = choices[m.cursor]
			m.state = stateEditField
			m.editValue = m.getAgentField(choices[m.cursor])
			m.textInput = textinput.New()
			m.textInput.SetValue(m.editValue)
			m.textInput.Placeholder = choices[m.cursor]
			m.textInput.Focus()
		}
	case "esc":
		m.state = stateMainMenu
		m.cursor = 0
	case "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m *wizardModel) handleGatewaySettings(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	choices := []string{
		"Host",
		"Port",
		"<- Back",
	}

	switch msg.String() {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(choices)-1 {
			m.cursor++
		}
	case "enter", " ":
		if m.cursor == len(choices)-1 {
			m.state = stateMainMenu
			m.cursor = 0
		} else {
			m.editFieldName = choices[m.cursor]
			m.state = stateEditField
			m.editValue = m.getGatewayField(choices[m.cursor])
			m.textInput = textinput.New()
			m.textInput.SetValue(m.editValue)
			m.textInput.Placeholder = choices[m.cursor]
			m.textInput.Focus()
		}
	case "esc":
		m.state = stateMainMenu
		m.cursor = 0
	case "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m *wizardModel) handleToolsSettings(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	choices := []string{
		"Web Search Provider",
		"Web Search API Key",
		"<- Back",
	}

	switch msg.String() {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(choices)-1 {
			m.cursor++
		}
	case "enter", " ":
		if m.cursor == len(choices)-1 {
			m.state = stateMainMenu
			m.cursor = 0
		} else {
			m.editFieldName = choices[m.cursor]
			m.state = stateEditField
			m.editValue = m.getToolsField(choices[m.cursor])
			m.textInput = textinput.New()
			m.textInput.SetValue(m.editValue)
			m.textInput.Placeholder = choices[m.cursor]
			if choices[m.cursor] == "Web Search API Key" {
				m.textInput.EchoMode = textinput.EchoPassword
			}
			m.textInput.Focus()
		}
	case "esc":
		m.state = stateMainMenu
		m.cursor = 0
	case "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m *wizardModel) handleEditField(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEnter:
		if m.getPreviousState() == stateProviderMenu {
			previous := m.effectiveConnection()
			if err := m.selectPreset(); err != nil {
				m.inputError = err.Error()
				return m, nil
			}
			m.saveEditValue()
			if m.effectiveConnection() != previous {
				m.cfg.Agents.Model = ""
				m.cfg.Agents.API = ""
			}
		} else {
			m.saveEditValue()
		}
		m.inputError = ""
		m.state = m.getPreviousState()
		m.textInput = textinput.Model{}
	case tea.KeyEscape:
		m.inputError = ""
		m.state = m.getPreviousState()
		m.textInput = textinput.Model{}
	case tea.KeyCtrlC:
		return m, tea.Quit
	default:
		var cmd tea.Cmd
		m.textInput, cmd = m.textInput.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *wizardModel) handleViewSummary(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "enter", " ", "escape", "ctrl+c", "q":
		m.state = stateMainMenu
	}
	return m, nil
}

func (m *wizardModel) getPreviousState() wizardState {
	switch m.editFieldName {
	case "OpenAI", "Anthropic", "OpenRouter":
		return stateProviderMenu
	case "Model", "Temperature", "Max Tokens", "Context Window Tokens", "Max Tool Iterations":
		return stateAgentSettings
	case "Host", "Port":
		return stateGatewaySettings
	case "Web Search Provider", "Web Search API Key":
		return stateToolsSettings
	}
	return stateMainMenu
}

func (m *wizardModel) saveEditValue() {
	value := m.textInput.Value()

	switch m.editFieldName {
	case "OpenAI":
		if m.cfg.Providers.OpenAI == nil {
			m.cfg.Providers.OpenAI = make(map[string]any)
		}
		m.cfg.Providers.OpenAI["api_key"] = strings.TrimSpace(value)
	case "Anthropic":
		if m.cfg.Providers.Anthropic == nil {
			m.cfg.Providers.Anthropic = make(map[string]any)
		}
		m.cfg.Providers.Anthropic["api_key"] = strings.TrimSpace(value)
	case "OpenRouter":
		if m.cfg.Providers.OpenRouter == nil {
			m.cfg.Providers.OpenRouter = make(map[string]any)
		}
		m.cfg.Providers.OpenRouter["api_key"] = strings.TrimSpace(value)
	case "Model":
		m.cfg.Agents.Model = value
	case "Temperature":
		fmt.Sscanf(value, "%f", &m.cfg.Agents.Temperature)
	case "Max Tokens":
		fmt.Sscanf(value, "%d", &m.cfg.Agents.MaxTokens)
	case "Context Window Tokens":
		fmt.Sscanf(value, "%d", &m.cfg.Agents.ContextWindowTokens)
	case "Max Tool Iterations":
		fmt.Sscanf(value, "%d", &m.cfg.Agents.MaxToolIterations)
	case "Host":
		m.cfg.Gateway.Host = value
	case "Port":
		fmt.Sscanf(value, "%d", &m.cfg.Gateway.Port)
	case "Web Search Provider":
		m.cfg.Tools.Web.SearchProvider = value
	case "Web Search API Key":
		m.cfg.Tools.Web.SearchAPIKey = value
	}
}

// Match the runtime's alphabetical auto selection before editing credentials.
func (m *wizardModel) effectiveConnection() string {
	name := strings.ToLower(m.cfg.Agents.Provider)
	if name != "" && name != "auto" {
		return name
	}
	names := configuredProviders(m.cfg.Providers)
	if len(names) == 0 {
		return ""
	}
	for i := range names {
		names[i] = strings.ToLower(names[i])
	}
	return slices.Min(names)
}

func (m *wizardModel) getProviderAPIKey(provider string) string {
	var providerMap map[string]any
	switch provider {
	case "OpenAI":
		providerMap = m.cfg.Providers.OpenAI
	case "Anthropic":
		providerMap = m.cfg.Providers.Anthropic
	case "OpenRouter":
		providerMap = m.cfg.Providers.OpenRouter
	}
	if providerMap == nil {
		return ""
	}
	if v, ok := providerMap["api_key"].(string); ok {
		return v
	}
	return ""
}

func (m *wizardModel) getAgentField(field string) string {
	switch field {
	case "Model":
		return m.cfg.Agents.Model
	case "Temperature":
		return fmt.Sprintf("%f", m.cfg.Agents.Temperature)
	case "Max Tokens":
		return fmt.Sprintf("%d", m.cfg.Agents.MaxTokens)
	case "Context Window Tokens":
		return fmt.Sprintf("%d", m.cfg.Agents.ContextWindowTokens)
	case "Max Tool Iterations":
		return fmt.Sprintf("%d", m.cfg.Agents.MaxToolIterations)
	}
	return ""
}

func (m *wizardModel) getGatewayField(field string) string {
	switch field {
	case "Host":
		return m.cfg.Gateway.Host
	case "Port":
		return fmt.Sprintf("%d", m.cfg.Gateway.Port)
	}
	return ""
}

func (m *wizardModel) getToolsField(field string) string {
	switch field {
	case "Web Search Provider":
		return m.cfg.Tools.Web.SearchProvider
	case "Web Search API Key":
		return m.cfg.Tools.Web.SearchAPIKey
	}
	return ""
}

func (m *wizardModel) viewConfigSummary() string {
	summary := "\n=== Configuration Summary ===\n\n"
	summary += "Agent Settings:\n"
	summary += fmt.Sprintf("  Model: %s\n", m.cfg.Agents.Model)
	summary += fmt.Sprintf("  Provider: %s\n", m.cfg.Agents.Provider)
	summary += fmt.Sprintf("  Temperature: %.1f\n", m.cfg.Agents.Temperature)
	summary += fmt.Sprintf("  Max Tokens: %d\n", m.cfg.Agents.MaxTokens)
	summary += fmt.Sprintf("  Context Window: %d\n", m.cfg.Agents.ContextWindowTokens)
	summary += fmt.Sprintf("  Max Tool Iterations: %d\n\n", m.cfg.Agents.MaxToolIterations)

	summary += "Gateway:\n"
	summary += fmt.Sprintf("  Host: %s\n", m.cfg.Gateway.Host)
	summary += fmt.Sprintf("  Port: %d\n\n", m.cfg.Gateway.Port)

	summary += "Tools:\n"
	summary += fmt.Sprintf("  Web Search Provider: %s\n\n", m.cfg.Tools.Web.SearchProvider)

	summary += "Providers:\n"
	for _, name := range wizardProviderNames() {
		status := "not configured"
		if m.getProviderAPIKey(name) != "" {
			status = "configured"
		}
		summary += fmt.Sprintf("  %s: %s\n", name, status)
	}

	return summary
}

func (m *wizardModel) View() string {
	if m.state == stateConnectionAddress || m.state == stateConnectionKey || m.state == stateConnectionModel {
		return m.viewConnectionField()
	}
	if m.state == stateEditField {
		return m.viewEditField()
	}

	var s string

	// Nice banner
	s += "\n"
	s += titleStyle.Render("╔══════════════════════════════════════════╗") + "\n"
	s += titleStyle.Render("║     Ori Configuration Wizard        ║") + "\n"
	s += titleStyle.Render("╚══════════════════════════════════════════╝") + "\n"
	s += "\n"

	switch m.state {
	case stateMainMenu:
		s += m.viewMainMenu()
	case stateProviderMenu:
		s += m.viewChoiceMenu("Model connection", m.connectionChoices())
	case stateConnectionProtocol:
		s += m.viewChoiceMenu("Protocol", protocolLabels())
	case stateConnectionAccount:
		s += m.viewChoiceMenu("Account for this API key", []string{"Different account: reset connection settings", "Same account: keep connection settings"})
	case stateAgentSettings:
		s += m.viewAgentSettings()
	case stateGatewaySettings:
		s += m.viewGatewaySettings()
	case stateToolsSettings:
		s += m.viewToolsSettings()
	case stateViewSummary:
		s += m.viewSummary()
	}

	s += dimmedStyle.Render("\nPress Ctrl+C or Q to exit\n")

	return s
}

func (m *wizardModel) viewMainMenu() string {
	choices := []string{
		"[P] LLM Provider",
		"[A] Agent Settings",
		"[G] Gateway",
		"[T] Tools",
		"[V] View Configuration",
		"[S] Save and Exit",
		"[X] Exit Without Saving",
	}

	var s string
	s += headerStyle.Render("Main Menu") + "\n"
	s += "\n"
	for i, choice := range choices {
		cursor := "  "
		if m.cursor == i {
			cursor = selectedStyle.Render("► ")
			choice = selectedStyle.Render(choice)
		}
		s += fmt.Sprintf("%s%s\n", cursor, choice)
	}
	return s
}

func (m *wizardModel) viewChoiceMenu(title string, choices []string) string {
	var s string
	s += headerStyle.Render(title) + "\n"
	s += "\n"

	for i, choice := range choices {
		cursor := "  "
		if m.cursor == i {
			cursor = selectedStyle.Render("► ")
			choice = selectedStyle.Render(choice)
		}
		s += fmt.Sprintf("%s%s\n", cursor, choice)
	}
	return s
}

func (m *wizardModel) viewAgentSettings() string {
	fields := []struct {
		name  string
		value string
	}{
		{"Model", m.cfg.Agents.Model},
		{"Temperature", fmt.Sprintf("%f", m.cfg.Agents.Temperature)},
		{"Max Tokens", fmt.Sprintf("%d", m.cfg.Agents.MaxTokens)},
		{"Context Window Tokens", fmt.Sprintf("%d", m.cfg.Agents.ContextWindowTokens)},
		{"Max Tool Iterations", fmt.Sprintf("%d", m.cfg.Agents.MaxToolIterations)},
	}

	var s string
	s += headerStyle.Render("Agent Settings") + "\n"
	s += "\n"

	for i, f := range fields {
		cursor := "  "
		display := fmt.Sprintf("%s: %s", fieldStyle.Render(f.name), valueStyle.Render(f.value))
		if m.cursor == i {
			cursor = selectedStyle.Render("► ")
			display = selectedStyle.Render(f.name+": ") + valueStyle.Render(f.value)
		}
		s += fmt.Sprintf("%s%s\n", cursor, display)
	}

	cursor := "  "
	backText := "<- Back"
	if m.cursor == len(fields) {
		cursor = selectedStyle.Render("► ")
		backText = selectedStyle.Render(backText)
	}
	s += fmt.Sprintf("%s%s\n", cursor, backText)

	return s
}

func (m *wizardModel) viewGatewaySettings() string {
	fields := []struct {
		name  string
		value string
	}{
		{"Host", m.cfg.Gateway.Host},
		{"Port", fmt.Sprintf("%d", m.cfg.Gateway.Port)},
	}

	var s string
	s += headerStyle.Render("Gateway Settings") + "\n"
	s += "\n"

	for i, f := range fields {
		cursor := "  "
		display := fmt.Sprintf("%s: %s", fieldStyle.Render(f.name), valueStyle.Render(f.value))
		if m.cursor == i {
			cursor = selectedStyle.Render("► ")
			display = selectedStyle.Render(f.name+": ") + valueStyle.Render(f.value)
		}
		s += fmt.Sprintf("%s%s\n", cursor, display)
	}

	cursor := "  "
	backText := "<- Back"
	if m.cursor == len(fields) {
		cursor = selectedStyle.Render("► ")
		backText = selectedStyle.Render(backText)
	}
	s += fmt.Sprintf("%s%s\n", cursor, backText)

	return s
}

func (m *wizardModel) viewToolsSettings() string {
	fields := []struct {
		name  string
		value string
	}{
		{"Web Search Provider", m.cfg.Tools.Web.SearchProvider},
		{"Web Search API Key", maskString(m.cfg.Tools.Web.SearchAPIKey)},
	}

	var s string
	s += headerStyle.Render("Tools Settings") + "\n"
	s += "\n"

	for i, f := range fields {
		cursor := "  "
		display := fmt.Sprintf("%s: %s", fieldStyle.Render(f.name), valueStyle.Render(f.value))
		if m.cursor == i {
			cursor = selectedStyle.Render("► ")
			display = selectedStyle.Render(f.name+": ") + valueStyle.Render(f.value)
		}
		s += fmt.Sprintf("%s%s\n", cursor, display)
	}

	cursor := "  "
	backText := "<- Back"
	if m.cursor == len(fields) {
		cursor = selectedStyle.Render("► ")
		backText = selectedStyle.Render(backText)
	}
	s += fmt.Sprintf("%s%s\n", cursor, backText)

	return s
}

func (m *wizardModel) viewSummary() string {
	var s string
	s += "\n" + headerStyle.Render("Configuration Summary") + "\n"
	s += "\n"
	s += headerStyle.Render("Agent Settings") + "\n"
	s += fmt.Sprintf("  %s: %s\n", fieldStyle.Render("Model"), valueStyle.Render(m.cfg.Agents.Model))
	s += fmt.Sprintf("  %s: %s\n", fieldStyle.Render("Provider"), valueStyle.Render(m.cfg.Agents.Provider))
	s += fmt.Sprintf("  %s: %.1f\n", fieldStyle.Render("Temperature"), m.cfg.Agents.Temperature)
	s += fmt.Sprintf("  %s: %d\n", fieldStyle.Render("Max Tokens"), m.cfg.Agents.MaxTokens)
	s += fmt.Sprintf("  %s: %d\n", fieldStyle.Render("Context Window"), m.cfg.Agents.ContextWindowTokens)
	s += fmt.Sprintf("  %s: %d\n", fieldStyle.Render("Max Tool Iterations"), m.cfg.Agents.MaxToolIterations)
	s += "\n"

	s += headerStyle.Render("Gateway") + "\n"
	s += fmt.Sprintf("  %s: %s\n", fieldStyle.Render("Host"), valueStyle.Render(m.cfg.Gateway.Host))
	s += fmt.Sprintf("  %s: %d\n", fieldStyle.Render("Port"), m.cfg.Gateway.Port)
	s += "\n"

	s += headerStyle.Render("Tools") + "\n"
	s += fmt.Sprintf("  %s: %s\n", fieldStyle.Render("Web Search Provider"), valueStyle.Render(m.cfg.Tools.Web.SearchProvider))
	s += "\n"

	s += dimmedStyle.Render("Press Enter to continue...") + "\n"

	return s
}

func (m *wizardModel) viewEditField() string {
	var s string
	s += titleStyle.Render("\n=== Edit " + m.editFieldName + " ===\n\n")

	prompt := fieldStyle.Render("Enter new value: ")

	// Show text input
	s += prompt + m.textInput.View() + "\n"
	if m.getPreviousState() == stateProviderMenu && m.getProviderAPIKey(m.editFieldName) != "" {
		s += dimmedStyle.Render("Leave blank to remove the saved key.") + "\n"
	}

	if m.inputError != "" {
		s += warningStyle.Render(m.inputError) + "\n"
	}
	s += dimmedStyle.Render("\nEnter to save, Escape to cancel\n")

	return s
}

func maskString(s string) string {
	if len(s) <= 4 {
		return "****"
	}
	return "****" + s[len(s)-4:]
}

// RunWizard runs the interactive onboard wizard
func RunWizard(configPath, workspace string) (*config.Config, bool, error) {
	if err := config.ValidateEditablePath(configPath); err != nil {
		return nil, false, err
	}
	cfg := getDefaultConfig()
	var original map[string]any
	if _, err := os.Stat(configPath); err == nil {
		loaded, err := config.Load(configPath)
		if err != nil {
			return nil, false, err
		}
		cfg = *loaded
		original = wizardFields(&cfg)
	} else if !os.IsNotExist(err) {
		return nil, false, err
	}

	if workspace != "" {
		cfg.Agents.Workspace = workspace
	}

	// Create model with full initialization
	model := &wizardModel{
		cfg:         cfg,
		state:       stateMainMenu,
		cursor:      0,
		fieldCursor: 0,
	}

	// Use standard tea.NewProgram without custom signal handling
	// Let bubbletea handle Ctrl+C properly with alt screen
	p := tea.NewProgram(model, tea.WithAltScreen())

	// Run the program and get the final model
	finalModel, err := p.Run()
	if err != nil {
		return nil, false, err
	}

	wm, ok := finalModel.(*wizardModel)
	if !ok {
		return nil, false, fmt.Errorf("unexpected model type")
	}

	if wm.saved {
		if original == nil {
			err = createConfig(configPath, &wm.cfg)
		} else {
			err = saveConfig(&wm.cfg, configPath, original)
		}
		if err != nil {
			return nil, false, err
		}
		return &wm.cfg, true, nil
	}

	return nil, false, nil
}

func getDefaultConfig() config.Config {
	return config.Config{
		Agents: config.AgentDefaults{
			Provider:            "auto",
			MaxTokens:           8192,
			ContextWindowTokens: 65536,
			Temperature:         0.1,
			MaxToolIterations:   40,
		},
		Gateway: config.GatewayConfig{
			Host: "0.0.0.0",
			Port: config.DefaultGatewayPort,
		},
	}
}

// createConfig only creates new files, including when two onboard commands race.
func createConfig(path string, cfg *config.Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := config.ValidateEditablePath(path); err != nil {
		return err
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		// Use the same field names and omissions as the JSON representation.
		var fields map[string]any
		if err := yaml.Unmarshal(data, &fields); err != nil {
			return err
		}
		data, err = yaml.Marshal(fields)
		if err != nil {
			return err
		}
	default:
		data = append(data, '\n')
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return err
	}
	return file.Close()
}

func wizardFields(cfg *config.Config) map[string]any {
	webSettings := map[string]any{
		"search_provider": cfg.Tools.Web.SearchProvider,
	}
	webSettings["search_api_key"] = cfg.Tools.Web.SearchAPIKey
	providers := map[string]any{}
	for name, slot := range map[string]map[string]any{
		"openai": cfg.Providers.OpenAI, "anthropic": cfg.Providers.Anthropic,
		"openrouter": cfg.Providers.OpenRouter,
	} {
		if slot != nil {
			preset := map[string]any{}
			for _, field := range []string{"api_base", "api_key"} {
				if v, ok := slot[field].(string); ok {
					preset[field] = v
				}
			}
			providers[name] = preset
		}
	}
	connections := map[string]any{}
	for name, conn := range cfg.Providers.Connections {
		fields := map[string]any{"api": conn.API, "api_base": conn.APIBase, "api_key": conn.APIKey}
		fields["responses_store"] = conn.ResponsesStore
		fields["responses_web_search"] = conn.ResponsesWebSearch
		fields["responses_vector_store_ids"] = slices.Clone(conn.ResponsesVectorStoreIDs)
		connections[name] = fields
	}
	providers["connections"] = connections
	return map[string]any{
		"agents": map[string]any{
			"api":                   cfg.Agents.API,
			"workspace":             cfg.Agents.Workspace,
			"model":                 cfg.Agents.Model,
			"provider":              cfg.Agents.Provider,
			"max_tokens":            cfg.Agents.MaxTokens,
			"context_window_tokens": cfg.Agents.ContextWindowTokens,
			"temperature":           cfg.Agents.Temperature,
			"max_tool_iterations":   cfg.Agents.MaxToolIterations,
		},
		"gateway": map[string]any{
			"host": cfg.Gateway.Host,
			"port": cfg.Gateway.Port,
		},
		"tools": map[string]any{
			"web": webSettings,
		},
		"providers": providers,
	}
}

func saveConfig(cfg *config.Config, path string, original map[string]any) error {
	patch := wizardFields(cfg)
	pruneUnchanged(patch, original)
	if len(patch) == 0 {
		return nil
	}
	return config.PatchConfigFileChecked(path, patch, func(latest *config.Config) error {
		current := wizardFields(latest)
		// Provider, model and override form one selection. A connection's
		// credentials, endpoint and hosted tools must also move together.
		agents, _ := patch["agents"].(map[string]any)
		selectionChanged := false
		for _, key := range []string{"provider", "api", "model"} {
			if _, ok := agents[key]; ok {
				selectionChanged = true
			}
		}
		providers, _ := patch["providers"].(map[string]any)
		names := map[string]bool{}
		for name := range providers {
			if name != "connections" {
				names[name] = true
			}
		}
		connections, _ := providers["connections"].(map[string]any)
		for name := range connections {
			names[name] = true
		}
		if selectionChanged {
			for _, key := range []string{"provider", "api", "model"} {
				if original["agents"].(map[string]any)[key] != current["agents"].(map[string]any)[key] {
					return fmt.Errorf("model selection changed on disk; reopen the wizard")
				}
			}
			names[strings.ToLower(cfg.Agents.Provider)] = true
		}
		for name := range names {
			if !reflect.DeepEqual(wizardProviderFields(original, name), wizardProviderFields(current, name)) {
				return fmt.Errorf("connection %q changed on disk; reopen the wizard", name)
			}
		}
		return nil
	})
}

func wizardProviderFields(fields map[string]any, name string) any {
	providers := fields["providers"].(map[string]any)
	connections := providers["connections"].(map[string]any)
	if conn, ok := connections[name]; ok {
		return conn
	}
	if name == "connections" {
		return nil
	}
	return providers[name]
}

// Keep only the fields the user edited.
func pruneUnchanged(patch, original map[string]any) {
	for key, value := range patch {
		if nested, ok := value.(map[string]any); ok {
			before, _ := original[key].(map[string]any)
			pruneUnchanged(nested, before)
			if len(nested) == 0 {
				delete(patch, key)
			}
		} else if reflect.DeepEqual(value, original[key]) {
			delete(patch, key)
		}
	}
}
