package main

import (
	"fmt"
	"strings"
	"time"

	"ori/internal/bus"
	"ori/internal/llm"
	"ori/internal/runtime"
	"ori/internal/tool"

	tea "charm.land/bubbletea/v2"
)

func (m *interactiveModel) tickSpinner() tea.Cmd {
	if m.tickPending || !m.waiting {
		return nil
	}
	m.tickPending = true
	delay := 100 * time.Millisecond
	if m.status == "responding" {
		delay = time.Second
	}
	return tea.Tick(delay, func(time.Time) tea.Msg { return spinnerTickMsg{} })
}

func (m *interactiveModel) deferResponse(msg responseMsg) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(100 * time.Millisecond)
		msg.fallback = true
		return msg
	}
}

// Update is the tea.Model entry point. It handles tickers, runtime events,
// final outbound messages, and keyboard input. Runtime events and outbound
// messages are delivered by the pump goroutine (see tui_model.go) rather than
// polled from Update, so each branch only needs to return the cmd it truly
// needs — never the "keep polling" plumbing.
func (m *interactiveModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case spinnerTickMsg:
		m.tickPending = false
		if m.waiting && m.status != "responding" {
			m.spinnerIdx = (m.spinnerIdx + 1) % len(spinnerFrames)
		}
		return m, m.tickSpinner()

	case responseMsg:
		if (msg.sessionKey != "" && msg.sessionKey != m.sessionKey) || (msg.chatID != "" && msg.chatID != m.chatID) {
			if msg.receipt != nil {
				msg.receipt.Receive(func() error { return fmt.Errorf("target CLI session changed") })
			}
			return m, nil
		}
		if msg.receipt != nil {
			msg.receipt.Receive(func() error {
				m.transcript.appendSystemBlock(m.nextBlockID("reminder"), systemLevelInfo, msg.content, time.Now())
				m.refreshTranscriptViewport()
				m.viewVersion++
				return nil
			})
			return m, nil
		}
		m.mu.Lock()
		if !msg.submittedAt.IsZero() && msg.submittedAt.Before(m.runSubmittedAt) {
			m.mu.Unlock()
			return m, nil
		}
		if msg.toolMessage {
			m.transcript.appendSystemBlock(m.nextBlockID("system"), systemLevelInfo, msg.content, time.Now())
			m.refreshTranscriptViewport()
			m.viewVersion++
			m.mu.Unlock()
			return m, nil
		}
		// If the runtime event stream is still expected to produce the final,
		// defer the outbound-based finalization by 100ms so the UI preserves
		// the richer agent_end path.
		if (msg.agentEventFinal || (m.runtimeStarted && msg.stopReason != "")) && !msg.fallback && m.active && !m.responseReceived {
			m.mu.Unlock()
			return m, m.deferResponse(msg)
		}
		if m.finalizeTranscriptFromOutbound(msg.content, msg.reasoning, msg.stopReason) {
			m.refreshTranscriptViewport()
			m.viewVersion++
		}
		m.mu.Unlock()
		return m, nil

	case approvalRequestMsg:
		if msg.sessionKey != m.sessionKey {
			return m, nil
		}
		m.mu.Lock()
		m.addApproval(msg.prompt)
		m.mu.Unlock()
		if msg.prompt.Done == nil {
			return m, nil
		}
		return m, func() tea.Msg {
			select {
			case <-msg.prompt.Done:
				return approvalFinishedMsg{}
			case <-m.done:
				return nil
			}
		}
	case approvalFinishedMsg:
		m.mu.Lock()
		m.dropFinishedApprovals()
		m.mu.Unlock()
		return m, nil

	case runtimeEventMsg:
		if (msg.ev.SessionID != "" && msg.ev.SessionID != m.sessionKey) || (!msg.ev.Timestamp.IsZero() && msg.ev.Timestamp.Before(m.runSubmittedAt)) {
			return m, nil
		}
		m.mu.Lock()
		if msg.ev.Kind == runtime.EventAgentEnd && len(m.approvals) > 0 {
			m.dropFinishedApprovals()
		}
		if m.active && !m.runtimeStarted {
			m.runtimeStarted = true
			if m.stopRequested {
				m.abortCurrentRun()
			}
		}
		if m.reduceRuntimeEvent(msg.ev) {
			m.refreshTranscriptViewport()
			m.viewVersion++
		}
		m.mu.Unlock()
		return m, m.tickSpinner()

	case tea.WindowSizeMsg:
		m.terminalHeight = msg.Height
		m.resizeTranscriptViewport(msg.Width, transcriptViewportHeightFor(msg.Height))
		return m, nil

	case tea.PasteMsg:
		if m.panel != nil {
			if m.panel.editingKey != "" {
				m.panel.editValue += strings.Join(strings.FieldsFunc(msg.Content, func(r rune) bool { return r == '\r' || r == '\n' }), " ")
				m.viewVersion++
			}
			return m, nil
		}
		if m.focus != focusInput {
			return m, nil
		}
	case tea.MouseWheelMsg:
		return m.handleMouse(msg)

	case tea.KeyPressMsg:
		switch msg.Keystroke() {
		case "ctrl+c", "ctrl+d":
			if m.active {
				m.cancelActiveAssistant()
				m.quitting = true
				m.shutdown()
				m.refreshTranscriptViewport()
				m.viewVersion++
				return m, tea.Quit
			}
			m.quitting = true
			m.shutdown()
			m.viewVersion++
			return m, tea.Quit
		}
		if len(m.approvals) > 0 {
			return m, m.handleApprovalKey(msg)
		}
		if msg.Keystroke() == "ctrl+o" {
			m.toolsExpanded = !m.toolsExpanded
			m.refreshTranscriptViewport()
			m.viewVersion++
			return m, nil
		}
		if m.panel != nil {
			if handled, cmd := m.handleManagementPanelKey(msg); handled {
				return m, cmd
			}
		}
		if m.focus == focusTranscript {
			if msg.Code == tea.KeyEsc {
				m.focus = focusInput
				m.viewVersion++
				return m, nil
			}
			return m, m.scrollTranscriptViewport(msg)
		}
		switch msg.Code {
		case tea.KeyPgUp, tea.KeyPgDown:
			m.focus = focusTranscript
			return m, m.scrollTranscriptViewport(msg)
		case tea.KeyEsc:
			if m.active && !m.stopRequested {
				m.stopRequested = true
				if m.runtimeStarted {
					m.abortCurrentRun()
				}
				m.viewVersion++
			}
			return m, nil
		}
		switch msg.Code {
		case tea.KeyTab:
			if m.waiting {
				return m, nil
			}
			if m.acceptSlashCommandCompletion() {
				return m, nil
			}
		case tea.KeyUp:
			if !m.waiting && m.moveSlashCommandSelection(-1) {
				return m, nil
			}
			if cmd, handled := m.handleTranscriptArrowKey(msg); handled {
				return m, cmd
			}
		case tea.KeyDown:
			if !m.waiting && m.moveSlashCommandSelection(1) {
				return m, nil
			}
			if cmd, handled := m.handleTranscriptArrowKey(msg); handled {
				return m, cmd
			}
		case tea.KeyEnter:
			if m.active && m.stopRequested {
				return m, nil
			}
			return m.handleEnter()
		}
	}
	var cmd tea.Cmd
	m.textInput, cmd = m.textInput.Update(msg)
	return m, cmd
}

func (m *interactiveModel) handleMouse(msg tea.MouseWheelMsg) (tea.Model, tea.Cmd) {
	if msg.Button != tea.MouseWheelUp && msg.Button != tea.MouseWheelDown {
		return m, nil
	}
	if m.panel != nil {
		return m, nil
	}
	return m, m.scrollTranscriptViewport(msg)
}

func (m *interactiveModel) handleTranscriptArrowKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	switch msg.Code {
	case tea.KeyUp, tea.KeyDown:
		return m.scrollTranscriptViewport(msg), true
	default:
		return nil, false
	}
}

func (m *interactiveModel) scrollTranscriptViewport(msg tea.Msg) tea.Cmd {
	if m.viewport.Width() <= 0 || m.viewport.Height() <= 0 {
		m.resizeTranscriptViewport(getTerminalWidth(), transcriptViewportHeight())
	}
	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	if m.viewport.AtBottom() {
		m.clearNewTranscriptOutput()
	}
	m.viewVersion++
	return cmd
}

func (m *interactiveModel) handleEnter() (tea.Model, tea.Cmd) {
	userInput := strings.TrimSpace(m.textInput.Value())
	if userInput == "" {
		m.textInput.SetValue("")
		return m, nil
	}
	lower := strings.ToLower(userInput)
	if lower == "exit" || lower == "quit" || lower == ":q" {
		m.textInput.SetValue("")
		m.quitting = true
		m.shutdown()
		return m, tea.Quit
	}
	if strings.HasPrefix(userInput, "/") {
		if m.shouldCompleteSlashCommandOnEnter(userInput) && m.acceptSlashCommandCompletion() {
			return m, nil
		}
		m.textInput.SetValue("")
		if handled, cmd := m.handleSlashCommand(userInput); handled {
			return m, cmd
		}
	} else {
		m.textInput.SetValue("")
	}
	return m, m.submitPrompt(userInput, userInput)
}

// handleRuntimeEvent keeps legacy tests on the transcript reducer path.
// Called with m.mu held.
func (m *interactiveModel) handleRuntimeEvent(ev runtime.Event) tea.Cmd {
	if !m.active && ev.Kind != runtime.EventAgentEnd {
		return nil
	}
	if m.reduceRuntimeEvent(ev) {
		m.refreshTranscriptViewport()
	}
	return nil
}

func cloneToolArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	return out
}

// Abort only after the dispatcher has reserved this run. Esc may arrive
// before the inbound message has reached it.
func (m *interactiveModel) abortCurrentRun() {
	if m.dispatcher != nil {
		m.dispatcher.AbortSession(m.sessionKey)
	}
}

// outboundFromAgentEventFinal reports whether an outbound message came from
// the agent_end path (so the TUI knows whether to prefer its own finalization).
func outboundFromAgentEventFinal(msg bus.OutboundMessage) bool {
	v, ok := msg.Metadata[bus.OutboundMetadataAgentEventFinal]
	if !ok {
		return false
	}
	fromEvent, ok := v.(bool)
	return ok && fromEvent
}

// contentsToString renders a tool_result payload (typically []llm.Content) into
// a short string for the TUI.
func contentsToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []llm.Content:
		var b strings.Builder
		for _, c := range x {
			if t, ok := c.(llm.TextContent); ok {
				b.WriteString(t.Text)
			}
		}
		return b.String()
	case tool.Result:
		return contentsToString(x.Content)
	case *tool.Result:
		if x == nil {
			return ""
		}
		return contentsToString(x.Content)
	}
	return fmt.Sprintf("%v", v)
}
