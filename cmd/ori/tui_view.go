package main

import (
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// View renders the full bubbletea view: transcript viewport, overlay panel,
// status bar, suggestions, and input line.
func (m *interactiveModel) View() tea.View {
	width := m.viewport.Width()
	if width <= 0 {
		width = getTerminalWidth()
	}
	padding := transcriptHorizontalPaddingFor(width)
	textInputOut, cursorColumn := m.inputLine(max(1, width-padding))
	viewportOut := m.viewport.View()
	asst := m.transcript.activeAssistant()
	var elapsed time.Duration
	if m.active && asst != nil && !asst.createdAt.IsZero() {
		elapsed = max(0, time.Since(asst.createdAt)).Truncate(time.Second)
	}
	key := viewCacheKey{
		elapsed:         elapsed,
		version:         m.viewVersion,
		spinnerIdx:      m.spinnerIdx,
		width:           width,
		textInput:       textInputOut,
		cursorColumn:    cursorColumn,
		terminalHeight:  m.terminalHeight,
		active:          m.active,
		waiting:         m.waiting,
		quitting:        m.quitting,
		status:          m.status,
		viewportContent: viewportOut,
		viewportWidth:   m.viewport.Width(),
		viewportHeight:  m.viewport.Height(),
		viewportYOffset: m.viewport.YOffset(),
		focus:           m.focus,
		viewMode:        normalizeTranscriptViewMode(m.viewMode),
		hasNewOutput:    m.hasNewTranscriptOutput,
	}
	// Cache hit: nothing relevant has changed since the last successful
	// render. Returning the stored string lets bubbletea's own diff detect a
	// no-op and skip writing to the terminal.
	if m.cachedViewOutput.Content != "" && m.cachedViewKey == key {
		return m.cachedViewOutput
	}

	sep := paddedViewLine(borderStyle.Render(strings.Repeat("─", max(1, width-padding*2))), padding, width)
	var s strings.Builder

	if m.quitting {
		s.WriteString(sep)
		s.WriteString(lipgloss.NewStyle().
			Foreground(lipgloss.Color("245")).
			Render("Goodbye!\n"))
		s.WriteString("\n")
		// Leaving the alt screen prints the goodbye line on the normal screen.
		out := tea.NewView(s.String())
		m.cachedViewKey = key
		m.cachedViewOutput = out
		return out
	}

	var footer strings.Builder
	if m.panel != nil {
		if strings.TrimSpace(viewportOut) != "" {
			footer.WriteString("\n")
		}
		footer.WriteString(m.renderManagementPanel())
	}
	footer.WriteString("\n")
	if m.hasNewTranscriptOutput {
		footer.WriteString(paddedViewLine(waitingStyle.Render("new transcript output below"), padding, width))
		footer.WriteString("\n")
	}
	approving := len(m.approvals) > 0
	// The live status line starts at the edge like ✦ and >; the finished
	// summary lines up with the indented transcript content.
	indent := 0
	if !m.active && !m.waiting {
		indent = contentIndent
	}
	if status := m.statusLine(asst, elapsed, width-padding*2-indent); status != "" && !approving {
		footer.WriteString(paddedViewLine(status, padding+indent, width))
		footer.WriteByte('\n')
	}
	footer.WriteString(sep)
	footer.WriteString("\n")
	if approving {
		footer.WriteString(padRenderedLines(m.renderApprovalPrompt(max(1, width-padding*2)), padding, width))
	} else {
		if suggestions := m.renderSlashCommandSuggestions(); suggestions != "" {
			footer.WriteString(padRenderedLines(strings.TrimRight(suggestions, "\n"), padding, width))
			footer.WriteString("\n")
		}
		footer.WriteString(strings.Repeat(" ", padding))
		footer.WriteString(textInputOut)
	}
	footerText := footer.String()

	if view := strings.TrimRight(viewportOut, "\n"); strings.TrimSpace(view) != "" {
		// Footer rows (new-output hint, slash suggestions, overlay panel) are
		// not reserved in the viewport height. When they would push the input
		// off screen, drop transcript rows from the top so the input stays put.
		if m.terminalHeight > 0 {
			view = lastLines(view, m.terminalHeight-inputBottomMargin-strings.Count(footerText, "\n")-1)
		}
		if view != "" {
			s.WriteString(view)
			s.WriteString("\n")
		}
	}
	s.WriteString(footerText)

	out := tea.NewView(s.String())
	out.AltScreen = true
	if m.focus == focusInput && m.panel == nil && !approving {
		row := strings.Count(out.Content, "\n")
		if m.terminalHeight > 0 {
			row = min(row, m.terminalHeight-1)
		}
		out.Cursor = tea.NewCursor(padding+cursorColumn, row)
	}
	out.Content += strings.Repeat("\n", inputBottomMargin)
	m.cachedViewKey = key
	m.cachedViewOutput = out
	return out
}

func (m *interactiveModel) statusLine(asst *assistantBlock, elapsed time.Duration, width int) string {
	if !m.active && !m.waiting {
		if asst != nil && asst.status == assistantStatusDone && !asst.completedAt.IsZero() && !asst.createdAt.IsZero() && !asst.keepTiming() {
			return waitingStyle.Render("Done · " + turnDuration(asst.completedAt.Sub(asst.createdAt)))
		}
		return ""
	}
	label := firstNonEmpty(m.status, "waiting")
	if asst != nil {
		label = transcriptStatusString(asst.status)
	}
	if asst != nil && asst.status == assistantStatusRunningTools {
		for i := len(asst.segments) - 1; i >= 0; i-- {
			if tool := asst.segments[i].tool; tool != nil && tool.status == toolStatusRunning {
				label = toolAction(tool)
				break
			}
		}
	}
	if m.stopRequested {
		label = "Stopping"
	}
	mark := "•"
	if label != "responding" {
		mark = spinnerFrames[m.spinnerIdx]
	}
	// Reserve room for the action before adding timing and keyboard hints.
	available := width - lipgloss.Width(mark) - 1
	minLabel := min(10, lipgloss.Width(label))
	if available < minLabel {
		return toolRunningStyle.Render(fitLine(label, max(1, width)))
	}
	suffix := " · " + turnDuration(elapsed)
	const stopHint = " · Esc to stop"
	if available-minLabel < lipgloss.Width(suffix) {
		suffix = ""
	} else if !m.stopRequested && m.focus == focusInput && m.panel == nil && available-minLabel >= lipgloss.Width(suffix+stopHint) {
		suffix += stopHint
	}
	return spinnerStyle.Render(mark) + " " + toolRunningStyle.Render(fitLine(label, available-lipgloss.Width(suffix))) + waitingStyle.Render(suffix)
}

// inputLine keeps the insertion point visible in the single-line editor.
// The terminal and its IME position the cursor in cells, while textinput edits runes.
func (m *interactiveModel) inputLine(width int) (string, int) {
	prompt := ansi.Truncate(m.textInput.Prompt, width-1, "")
	promptWidth := ansi.StringWidth(prompt)
	available := width - promptWidth
	value := []rune(m.textInput.Value())
	if len(value) == 0 {
		placeholder := ansi.Truncate(m.textInput.Placeholder, available, "")
		return prompt + m.textInput.Styles().Focused.Placeholder.Render(placeholder), promptWidth
	}

	pos := m.textInput.Position()
	before := string(value[:pos])
	cells := ansi.StringWidth(before)
	for cells >= available {
		cluster, size := ansi.FirstGraphemeCluster(before, ansi.GraphemeWidth)
		before = before[len(cluster):]
		cells -= size
	}
	after := ansi.Truncate(string(value[pos:]), available-cells, "")
	return prompt + before + after, promptWidth + cells
}

func transcriptViewportHeight() int {
	return transcriptViewportHeightFor(getTerminalHeight())
}

// inputBottomMargin is the number of blank rows kept below the input line so
// it does not sit flush against the bottom edge of the terminal.
const inputBottomMargin = 1

// transcriptViewportHeightFor reserves rows for the blank spacer, status line,
// separator, input line, and bottom margin below the transcript viewport.
func transcriptViewportHeightFor(terminalHeight int) int {
	h := terminalHeight - 4 - inputBottomMargin
	if h < 1 {
		return 1
	}
	return h
}

// lastLines keeps at most n trailing lines of s.
func lastLines(s string, n int) string {
	if n <= 0 {
		return ""
	}
	idx := len(s)
	for range n {
		idx = strings.LastIndexByte(s[:idx], '\n')
		if idx < 0 {
			return s
		}
	}
	return s[idx+1:]
}

func paddedViewLine(line string, padding, width int) string {
	if padding <= 0 {
		return fitLine(line, width)
	}
	return fitLine(strings.Repeat(" ", padding)+line, width)
}

func (m *interactiveModel) initTranscriptViewport(width, height int) {
	if width <= 0 {
		width = getTerminalWidth()
	}
	if height <= 0 {
		height = transcriptViewportHeight()
	}
	height = normalizeTranscriptViewportMaxHeight(height)
	m.viewportMaxHeight = height
	m.viewport = viewport.New(viewport.WithWidth(width), viewport.WithHeight(height))
	m.renderer = transcriptRenderer{}
	m.viewMode = normalizeTranscriptViewMode(m.viewMode)
	if m.focus != focusTranscript && m.focus != focusOverlay {
		m.focus = focusInput
	}
}

func (m *interactiveModel) resizeTranscriptViewport(width, height int) bool {
	if width <= 0 {
		width = getTerminalWidth()
	}
	if height <= 0 {
		height = transcriptViewportHeight()
	}
	height = normalizeTranscriptViewportMaxHeight(height)
	if m.viewport.Width() <= 0 || m.viewport.Height() <= 0 {
		m.viewportMaxHeight = height
		m.renderer = transcriptRenderer{}
		m.transcriptViewportText = m.renderTranscriptViewportContentForWidth(width)
		m.viewport = viewport.New(viewport.WithWidth(width), viewport.WithHeight(transcriptViewportHeightForContent(m.transcriptViewportText, height)))
		m.viewport.SetContent(m.transcriptViewportText)
		m.viewport.GotoBottom()
		m.clearNewTranscriptOutput()
		m.viewVersion++
		return true
	}
	wasAtBottom := m.viewport.AtBottom()
	widthChanged := m.viewport.Width() != width
	maxHeightChanged := m.viewportMaxHeight != height
	content := m.transcriptViewportText
	if widthChanged {
		content = m.renderTranscriptViewportContentForWidth(width)
	}
	nextHeight := transcriptViewportHeightForContent(content, height)
	if m.viewport.Width() == width && m.viewport.Height() == nextHeight && !maxHeightChanged {
		return false
	}
	m.viewportMaxHeight = height
	m.viewport.SetWidth(width)
	m.viewport.SetHeight(nextHeight)
	if widthChanged {
		m.transcriptViewportText = content
	}
	m.viewport.SetContent(m.transcriptViewportText)
	m.viewVersion++
	if wasAtBottom {
		m.viewport.GotoBottom()
		m.clearNewTranscriptOutput()
		return true
	}
	if m.viewport.AtBottom() {
		m.clearNewTranscriptOutput()
	}
	return true
}

func (m *interactiveModel) refreshTranscriptViewport() {
	if m.viewport.Width() <= 0 || m.viewport.Height() <= 0 {
		m.initTranscriptViewport(getTerminalWidth(), transcriptViewportHeight())
	}
	if m.viewportMaxHeight <= 0 {
		m.viewportMaxHeight = normalizeTranscriptViewportMaxHeight(m.viewport.Height())
	}
	wasAtBottom := m.viewport.AtBottom()
	wasEmpty := strings.TrimSpace(m.transcriptViewportText) == ""
	content := m.renderTranscriptViewportContent()
	contentChanged := content != m.transcriptViewportText
	nextHeight := transcriptViewportHeightForContent(content, m.viewportMaxHeight)
	heightChanged := m.viewport.Height() != nextHeight
	if heightChanged {
		m.viewport.SetHeight(nextHeight)
		m.viewVersion++
	}
	if contentChanged {
		m.transcriptViewportText = content
		m.viewVersion++
	}
	m.viewport.SetContent(content)
	if wasAtBottom || wasEmpty {
		m.viewport.GotoBottom()
		m.clearNewTranscriptOutput()
		return
	}
	if m.viewport.AtBottom() {
		m.clearNewTranscriptOutput()
		return
	}
	if contentChanged {
		m.markNewTranscriptOutput()
	}
}

func (m *interactiveModel) renderTranscriptViewportContent() string {
	return m.renderTranscriptViewportContentForWidth(m.viewport.Width())
}

// renderTranscriptViewportContentForWidth renders the startup banner followed
// by the transcript. The banner lives inside the frame so a full-screen
// redraw after a resize repaints it instead of erasing it.
func (m *interactiveModel) renderTranscriptViewportContentForWidth(width int) string {
	body := m.renderer.renderTranscript(m.transcript, renderContext{
		width:    width,
		focus:    m.focus,
		active:   m.active,
		now:      time.Now(),
		viewMode: normalizeTranscriptViewMode(m.viewMode),

		toolsExpanded: m.toolsExpanded,
	})
	if body == "" {
		return strings.TrimRight(m.banner, "\n")
	}
	return m.banner + body
}

func normalizeTranscriptViewportMaxHeight(height int) int {
	if height < 1 {
		return 1
	}
	return height
}

func transcriptViewportHeightForContent(content string, maxHeight int) int {
	maxHeight = normalizeTranscriptViewportMaxHeight(maxHeight)
	height := transcriptContentHeight(content)
	if height < 1 {
		height = 1
	}
	return min(height, maxHeight)
}

func transcriptContentHeight(content string) int {
	content = strings.TrimRight(content, "\n")
	if strings.TrimSpace(content) == "" {
		return 1
	}
	return strings.Count(content, "\n") + 1
}

func (m *interactiveModel) markNewTranscriptOutput() {
	if m.hasNewTranscriptOutput {
		return
	}
	m.hasNewTranscriptOutput = true
	m.viewVersion++
}

func (m *interactiveModel) clearNewTranscriptOutput() {
	if !m.hasNewTranscriptOutput {
		return
	}
	m.hasNewTranscriptOutput = false
	m.viewVersion++
}
