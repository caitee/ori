package main

import (
	"fmt"
	"strings"
	"time"

	appcore "ori/internal/app"
	"ori/internal/tool/shell"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"
)

var (
	approvalTitleStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
	approvalKeyStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("86")).Bold(true)
	approvalToolStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
)

type approvalFinishedMsg struct{}

type approvalRequestMsg struct {
	sessionKey string
	prompt     appcore.ApprovalPrompt
}

// pendingApproval is an approval request shown in the TUI, with the shell
// tool call it belongs to when the transcript has one.
type pendingApproval struct {
	prompt appcore.ApprovalPrompt
	tool   *toolCallSegment
}

func (m *interactiveModel) addApproval(prompt appcore.ApprovalPrompt) {
	tool := m.waitingShellTool(prompt.Command)
	if tool != nil {
		tool.awaitingApproval = true
		m.refreshTranscriptViewport()
	}
	m.approvals = append(m.approvals, pendingApproval{prompt: prompt, tool: tool})
	m.viewVersion++
}

// waitingShellTool finds the running shell call that issued command.
func (m *interactiveModel) waitingShellTool(command string) *toolCallSegment {
	asst := m.transcript.activeAssistant()
	if asst == nil {
		return nil
	}
	for i := len(asst.segments) - 1; i >= 0; i-- {
		tool := asst.segments[i].tool
		if tool == nil || tool.name != "shell" || tool.status != toolStatusRunning || tool.awaitingApproval {
			continue
		}
		if cmd, _ := tool.args["command"].(string); cmd == command {
			return tool
		}
	}
	return nil
}

// dropFinishedApprovals removes prompts whose requests no longer wait, such
// as those cancelled with the run. Requests from subagents that keep running
// after the turn ends stay on screen.
func (m *interactiveModel) dropFinishedApprovals() {
	var broker *appcore.CommandApprovals
	if m.dispatcher != nil {
		broker = m.dispatcher.Approvals()
	}
	kept := m.approvals[:0]
	for _, a := range m.approvals {
		if broker != nil && broker.Waiting(a.prompt.ID) {
			kept = append(kept, a)
			continue
		}
		if a.tool != nil {
			a.tool.awaitingApproval = false
		}
	}
	if len(kept) == len(m.approvals) {
		return
	}
	clear(m.approvals[len(kept):])
	m.approvals = kept
	m.refreshTranscriptViewport()
	m.viewVersion++
}

// handleApprovalKey answers the oldest approval request while one is shown.
// It captures every key so typing cannot answer a prompt by accident.
func (m *interactiveModel) handleApprovalKey(msg tea.KeyPressMsg) tea.Cmd {
	current := m.approvals[0]
	var decision shell.ApprovalDecision
	switch {
	case msg.Code == tea.KeyEsc || msg.Text == "n":
		decision = shell.ApprovalDenied
	case msg.Text == "y":
		decision = shell.ApprovalOnce
	case msg.Text == "a" && len(current.prompt.Rules) > 0:
		decision = shell.ApprovalForSession
	case msg.Code == tea.KeyPgUp || msg.Code == tea.KeyPgDown:
		return m.scrollTranscriptViewport(msg)
	default:
		return nil
	}
	m.approvals = m.approvals[1:]
	if current.tool != nil {
		current.tool.awaitingApproval = false
	}
	if m.dispatcher == nil || m.dispatcher.Approvals() == nil || !m.dispatcher.Approvals().Resolve(current.prompt.ID, decision) {
		m.transcript.appendSystemBlock(m.nextBlockID("system"), systemLevelInfo, "The approval request expired: "+current.prompt.Command, time.Now())
	}
	m.refreshTranscriptViewport()
	m.viewVersion++
	return nil
}

// approvalCommandMaxLines caps the command shown in the approval prompt so
// the choices stay on screen.
const approvalCommandMaxLines = 10

// renderApprovalPrompt replaces the input while a command waits for approval.
// The command is wrapped and, when long, folded after its first lines so the
// choices stay visible.
func (m *interactiveModel) renderApprovalPrompt(width int) string {
	prompt := m.approvals[0].prompt
	title := "Allow this command?"
	if n := len(m.approvals); n > 1 {
		title += fmt.Sprintf("  1 of %d", n)
	}
	lines := []string{approvalTitleStyle.Render(title), ""}
	const indent = "  "
	commandLines := strings.Split(wrapPlainText(prompt.Command, max(1, width-len(indent))), "\n")
	limit := approvalCommandMaxLines
	if m.terminalHeight > 0 {
		limit = min(limit, max(3, m.terminalHeight/3))
	}
	if len(commandLines) > limit {
		hidden := len(commandLines) - (limit - 1)
		commandLines = append(commandLines[:limit-1:limit-1], fmt.Sprintf("... %d more lines", hidden))
	}
	for _, line := range commandLines {
		lines = append(lines, indent+inputStyle.Render(line))
	}
	for _, reason := range prompt.Reasons {
		for _, line := range strings.Split(wrapPlainText(reason, max(1, width-len(indent))), "\n") {
			lines = append(lines, indent+waitingStyle.Render(line))
		}
	}
	lines = append(lines, "")
	choice := func(key, label string) string { return approvalKeyStyle.Render(key) + " " + inputStyle.Render(label) }
	choices := []string{choice("y", "Allow once")}
	if len(prompt.Rules) > 0 {
		choices = append(choices, choice("a", "Allow "+quoteRuleList(prompt.Rules)+" for this session"))
	}
	choices = append(choices, choice("n", "Deny"))
	row := strings.Join(choices, "    ")
	if lipgloss.Width(row) > width {
		lines = append(lines, choices...)
	} else {
		lines = append(lines, row)
	}
	return strings.Join(lines, "\n")
}

func quoteRuleList(rules []string) string {
	quoted := make([]string, len(rules))
	for i, r := range rules {
		quoted[i] = `"` + r + `"`
	}
	return strings.Join(quoted, ", ")
}
