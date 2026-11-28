package main

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"ori/internal/config"
	"ori/internal/llm/protocol"
)

// A draft stays separate from the selected connection until the model is confirmed.
type wizardConnection struct {
	name       string
	conn       config.Connection
	model      string
	newAccount bool
}

func wizardProtocols() []struct{ api, label string } {
	return []struct{ api, label string }{
		{protocol.Chat, "OpenAI Chat Completions"},
		{protocol.Responses, "OpenAI Responses"},
		{protocol.Anthropic, "Anthropic Messages"},
	}
}

func protocolLabels() []string {
	var names []string
	for _, p := range wizardProtocols() {
		names = append(names, p.label)
	}
	return append(names, "<- Back")
}

func (m *wizardModel) connectionChoices() []string {
	choices := append([]string{"New custom connection"}, wizardProviderNames()...)
	for _, name := range slices.Sorted(maps.Keys(m.cfg.Providers.Connections)) {
		choices = append(choices, "Edit connection: "+name)
	}
	return append(choices, "<- Back")
}

func (m *wizardModel) handleConnectionMenu(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	protocolMenu := m.state == stateConnectionProtocol
	var choices []string
	if protocolMenu {
		choices = protocolLabels()
	} else {
		choices = m.connectionChoices()
	}
	switch msg.String() {
	case "up", "k":
		m.cursor = max(0, m.cursor-1)
	case "down", "j":
		m.cursor = min(len(choices)-1, m.cursor+1)
	case "ctrl+c", "q":
		return m, tea.Quit
	case "enter", " ", "esc":
		if msg.String() == "esc" || m.cursor == len(choices)-1 {
			m.state = stateMainMenu
			if protocolMenu {
				m.state = stateProviderMenu
			}
			m.connection = wizardConnection{}
			m.cursor = 0
		} else if protocolMenu {
			m.connection.conn.API = wizardProtocols()[m.cursor].api
			return m, m.openConnectionField(stateConnectionAddress)
		} else if m.cursor == 0 {
			m.startConnection("")
		} else if m.cursor <= len(wizardProviderNames()) {
			m.editFieldName = choices[m.cursor]
			m.state = stateEditField
			m.textInput = textinput.New()
			m.textInput.Placeholder = "API Key"
			m.textInput.EchoMode = textinput.EchoPassword
			m.textInput.SetValue(m.getProviderAPIKey(m.editFieldName))
			return m, m.textInput.Focus()
		} else {
			m.startConnection(strings.TrimPrefix(choices[m.cursor], "Edit connection: "))
		}
	}
	return m, nil
}

// Clearing a saved key edits credentials only. Selecting a usable preset
// changes the model and protocol only when moving to another connection.
func (m *wizardModel) selectPreset() error {
	name := strings.ToLower(m.editFieldName)
	if strings.TrimSpace(m.textInput.Value()) == "" {
		if m.getProviderAPIKey(m.editFieldName) != "" {
			return nil
		}
		env := strings.ToUpper(name) + "_API_KEY"
		if os.Getenv(env) == "" {
			return fmt.Errorf("Enter an API key or set %s.", env)
		}
	}
	m.cfg.Agents.Provider = name
	return nil
}

func (m *wizardModel) startConnection(name string) {
	m.connection = wizardConnection{name: name, conn: m.cfg.Providers.Connections[name]}
	api := m.connection.conn.API
	if name != "" && name == m.effectiveConnection() {
		m.connection.model = m.cfg.Agents.Model
	}
	m.state = stateConnectionProtocol
	m.cursor = 0
	for i, p := range wizardProtocols() {
		if p.api == api {
			m.cursor = i
		}
	}
}

func (m *wizardModel) openConnectionField(state wizardState) tea.Cmd {
	m.state = state
	m.inputError = ""
	m.textInput = textinput.New()
	switch state {
	case stateConnectionAddress:
		m.textInput.Placeholder = "https://example.com/v1"
		m.textInput.SetValue(m.connection.conn.APIBase)
	case stateConnectionKey:
		m.textInput.Placeholder = "Optional for endpoints without authentication"
		m.textInput.EchoMode = textinput.EchoPassword
		m.textInput.SetValue(m.connection.conn.APIKey)
	case stateConnectionModel:
		m.textInput.Placeholder = "Model ID"
		m.textInput.SetValue(m.connection.model)
	}
	return m.textInput.Focus()
}

func (m *wizardModel) handleConnectionField(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyCtrlC:
		return m, tea.Quit
	case tea.KeyEscape:
		m.state = stateProviderMenu
		m.cursor = 0
		m.connection = wizardConnection{}
		m.textInput = textinput.Model{}
		m.inputError = ""
	case tea.KeyEnter:
		value := strings.TrimSpace(m.textInput.Value())
		switch m.state {
		case stateConnectionAddress:
			conn := &m.connection.conn
			if _, err := protocol.New(conn.API, value, ""); err != nil {
				m.inputError = "Enter an absolute HTTP(S) base URL without credentials, query or fragment."
				return m, nil
			}
			value = strings.TrimRight(value, "/")
			if value != strings.TrimRight(conn.APIBase, "/") {
				conn.APIKey = ""
				m.connection.resetAccountSettings()
			}
			conn.APIBase = value
			return m, m.openConnectionField(stateConnectionKey)
		case stateConnectionKey:
			conn := &m.connection.conn
			changed := conn.APIKey != value
			conn.APIKey = value
			hasOverride := m.connection.name == m.effectiveConnection() && m.cfg.Agents.API != ""
			if changed && m.connection.name != "" && !m.connection.newAccount && (conn.ResponsesStore || conn.ResponsesWebSearch || len(conn.ResponsesVectorStoreIDs) > 0 || hasOverride) {
				m.state = stateConnectionAccount
				m.cursor = 0
				m.textInput = textinput.Model{}
				return m, nil
			}
			return m, m.openConnectionField(stateConnectionModel)
		case stateConnectionModel:
			if value == "" {
				m.inputError = "Enter the model ID used by this endpoint."
				return m, nil
			}
			name := m.connection.name
			if name == "" {
				name = "custom"
				for i := 2; ; i++ {
					if _, used := m.cfg.Providers.Connections[name]; !used {
						break
					}
					name = fmt.Sprintf("custom-%d", i)
				}
			}
			if m.cfg.Providers.Connections == nil {
				m.cfg.Providers.Connections = make(map[string]config.Connection)
			}
			if name != m.effectiveConnection() || m.connection.newAccount || value != m.cfg.Agents.Model {
				m.cfg.Agents.API = ""
			}
			m.cfg.Providers.Connections[name] = m.connection.conn
			m.cfg.Agents.Provider = name
			m.cfg.Agents.Model = value
			m.connection = wizardConnection{}
			m.textInput = textinput.Model{}
			m.inputError = ""
			m.state = stateMainMenu
			m.cursor = 5 // Save and Exit
		}
	default:
		var cmd tea.Cmd
		m.textInput, cmd = m.textInput.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (draft *wizardConnection) resetAccountSettings() {
	draft.newAccount = true
	draft.conn.ResponsesStore = false
	draft.conn.ResponsesWebSearch = false
	draft.conn.ResponsesVectorStoreIDs = nil
}

func (m *wizardModel) handleConnectionAccount(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		m.cursor = 0
	case "down", "j":
		m.cursor = 1
	case "enter", " ":
		if m.cursor == 0 {
			m.connection.resetAccountSettings()
		}
		return m, m.openConnectionField(stateConnectionModel)
	case "esc":
		m.connection = wizardConnection{}
		m.state = stateProviderMenu
		m.cursor = 0
	case "ctrl+c", "q":
		return m, tea.Quit
	}
	return m, nil
}

func (m *wizardModel) viewConnectionField() string {
	title := "API base URL (include the version, e.g. /v1)"
	switch m.state {
	case stateConnectionKey:
		title = "API Key"
	case stateConnectionModel:
		title = "Model ID"
	}
	s := headerStyle.Render(title) + "\n\n" + m.textInput.View() + "\n"
	if m.inputError != "" {
		s += warningStyle.Render(m.inputError) + "\n"
	}
	return s + dimmedStyle.Render("\nEnter to confirm, Escape to cancel\n")
}
