package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type transcriptViewMode string

const (
	transcriptViewNormal transcriptViewMode = "normal"
	transcriptViewDetail transcriptViewMode = "detail"
)

func normalizeTranscriptViewMode(mode transcriptViewMode) transcriptViewMode {
	if mode == transcriptViewDetail {
		return transcriptViewDetail
	}
	return transcriptViewNormal
}

type renderContext struct {
	width    int
	focus    focusArea
	active   bool
	now      time.Time
	viewMode transcriptViewMode
	// toolsExpanded shows each tool call of finished turns in normal view.
	toolsExpanded bool
	// latestTurn marks the last assistant block, which carries the expand hint.
	latestTurn bool
}

type transcriptRenderer struct{}

// contentIndent is the indent of everything under a block header (✦ ori,
// a slash command) and of header-less blocks such as system notices. Block
// renderers lay out their body at contentWidth and indentContent shifts it
// once, so no body line carries its own leading spaces.
const contentIndent = 2

func contentWidth(width int) int {
	return max(1, width-contentIndent)
}

func indentContent(rendered string, width int) string {
	return padRenderedLines(rendered, contentIndent, width)
}

func (r transcriptRenderer) renderTranscript(tr transcript, ctx renderContext) string {
	ctx = normalizeRenderContext(ctx)
	padding := transcriptHorizontalPaddingFor(ctx.width)
	blockWidth := ctx.width - padding*2
	if blockWidth < 1 {
		blockWidth = 1
	}
	latest := -1
	for i := len(tr.blocks) - 1; i >= 0; i-- {
		if tr.blocks[i].kind == blockKindAssistant {
			latest = i
			break
		}
	}
	parts := make([]string, 0, len(tr.blocks))
	for i := range tr.blocks {
		blockCtx := ctx
		blockCtx.width = blockWidth
		blockCtx.active = isLiveAssistantBlock(tr.blocks[i], tr.activeAssistantID)
		blockCtx.latestTurn = i == latest
		rendered := strings.TrimRight(r.renderBlock(tr.blocks[i], blockCtx), "\n")
		if strings.TrimSpace(rendered) == "" {
			continue
		}
		parts = append(parts, padRenderedLines(rendered, padding, ctx.width))
	}
	return strings.Join(parts, "\n\n")
}

func isLiveAssistantBlock(b block, activeAssistantID string) bool {
	return b.kind == blockKindAssistant &&
		b.id != "" &&
		b.id == activeAssistantID &&
		b.assistant != nil &&
		!isTerminalAssistantStatus(b.assistant.status)
}

func (r transcriptRenderer) renderBlock(b block, ctx renderContext) string {
	ctx = normalizeRenderContext(ctx)
	switch b.kind {
	case blockKindUser:
		return r.renderUserBlock(b.user, ctx)
	case blockKindAssistant:
		return r.renderAssistantBlock(b.assistant, ctx)
	case blockKindCommand:
		return r.renderCommandBlock(b.command, ctx)
	case blockKindSystem:
		return r.renderSystemBlock(b.system, ctx)
	default:
		return ""
	}
}

func (r transcriptRenderer) renderUserBlock(user *userBlock, ctx renderContext) string {
	if user == nil || user.content == "" {
		return ""
	}
	ctx = normalizeRenderContext(ctx)
	return userMessageStyle.Render(wrapPrefixedPlainText("› ", user.content, ctx.width))
}

func (r transcriptRenderer) renderAssistantBlock(asst *assistantBlock, ctx renderContext) string {
	if asst == nil {
		return ""
	}
	var b strings.Builder
	header := "✦ ori"
	if asst.awaitingApproval() {
		header += " · waiting for approval"
	} else if status := transcriptStatusString(asst.status); status != "" && asst.status != assistantStatusDone {
		header += " · " + status
	}
	b.WriteString(spinnerStyle.Render(fitLine(header, ctx.width)))

	width := ctx.width
	ctx.width = contentWidth(width)
	// A blank line separates the header from the first piece of content.
	firstPiece := true
	writePiece := func(rendered string) {
		if firstPiece {
			firstPiece = false
			b.WriteString("\n\n")
			rendered = trimLeadingBlankLines(rendered)
		} else {
			b.WriteString("\n")
		}
		b.WriteString(indentContent(rendered, width))
	}

	collapseTools := ctx.viewMode == transcriptViewNormal && !ctx.toolsExpanded && !ctx.active && isTerminalAssistantStatus(asst.status)
	renderedText, summarizedTools := false, false
	for i := 0; i < len(asst.segments); i++ {
		seg := asst.segments[i]
		var rendered string
		if collapseTools && seg.kind == segmentKindTool {
			// One line for every call in the turn, where the first call was.
			// Reasoning between calls is hidden with them.
			end := i + 1
			for end < len(asst.segments) && (asst.segments[end].kind == segmentKindTool || asst.segments[end].kind == segmentKindReasoning) {
				end++
			}
			if !summarizedTools {
				rendered = renderCollapsedTools(asst.segments, ctx)
				summarizedTools = true
			}
			i = end - 1
			if rendered == "" {
				continue
			}
		} else if ctx.viewMode == transcriptViewNormal && groupableTool(seg.tool) {
			end := i + 1
			for end < len(asst.segments) && groupableTool(asst.segments[end].tool) && asst.segments[end].tool.name == seg.tool.name {
				end++
			}
			if end > i+1 {
				rendered = renderToolGroup(asst.segments[i:end], ctx.width)
				i = end - 1
			}
		}
		if rendered == "" {
			rendered = strings.TrimRight(r.renderSegment(seg, ctx), "\n")
		}
		if strings.TrimSpace(rendered) == "" {
			continue
		}
		if seg.kind == segmentKindText {
			renderedText = true
		}
		writePiece(rendered)
	}
	if !renderedText && asst.finalText != "" {
		writePiece(renderAssistantText(asst.finalText, ctx.width))
	}
	if asst.keepTiming() {
		b.WriteString("\n")
		b.WriteString(indentContent(waitingStyle.Render(fitLine(asst.timingSummary(), ctx.width)), width))
	}
	return b.String()
}

func trimLeadingBlankLines(s string) string {
	for {
		line, rest, ok := strings.Cut(s, "\n")
		if !ok || strings.TrimSpace(ansi.Strip(line)) != "" {
			return s
		}
		s = rest
	}
}

func (r transcriptRenderer) renderSegment(seg assistantSegment, ctx renderContext) string {
	switch seg.kind {
	case segmentKindReasoning:
		if seg.reasoning == nil {
			return ""
		}
		mode := reasoningModeCompleted
		if ctx.active {
			mode = reasoningModeLive
		}
		return renderReasoningBlockForWidth(seg.reasoning.text, mode, ctx.width, ctx.viewMode)
	case segmentKindText:
		if seg.text == nil || seg.text.text == "" {
			return ""
		}
		return renderAssistantText(seg.text.text, ctx.width)
	case segmentKindTool:
		return r.renderToolSegment(seg.tool, ctx)
	default:
		return ""
	}
}

func (r transcriptRenderer) renderToolSegment(tool *toolCallSegment, ctx renderContext) string {
	if tool == nil {
		return ""
	}
	ctx = normalizeRenderContext(ctx)
	if ctx.viewMode == transcriptViewNormal {
		return r.renderToolSummarySegment(tool, ctx)
	}
	var b strings.Builder
	icon, status, iconStyle := toolSegmentStatusParts(tool, ctx)
	name := firstNonEmpty(tool.name, "tool")
	if tool.orphan {
		name += " (orphan)"
	}
	header := fmt.Sprintf("%s %s%s", icon, name, status)
	b.WriteString(iconStyle.Render(fitLine(header, ctx.width)))
	b.WriteString("\n")

	for _, key := range sortedArgKeys(tool.args) {
		prefix := fmt.Sprintf("  │ %-10s ", truncateStr(key, 10))
		b.WriteString(toolArgsStyle.Render(fitPrefixedLine(prefix, formatArgValue(tool.args[key]), ctx.width)))
		b.WriteString("\n")
	}

	if tool.status == toolStatusRunning && tool.partial != "" {
		b.WriteString(renderToolPreviewForWidth("Preview", tool.partial, toolPreviewStyle, ctx.width, 4))
		return b.String()
	}
	if tool.status == toolStatusError && tool.result != "" {
		b.WriteString(renderToolPreviewForWidth("Error", tool.result, toolErrorStyle, ctx.width, 4))
		return b.String()
	}
	if tool.status == toolStatusDone && tool.result != "" {
		b.WriteString(renderToolPreviewForWidth("Result", tool.result, toolPreviewStyle, ctx.width, 4))
	}
	return b.String()
}

func (r transcriptRenderer) renderCommandBlock(cmd *commandBlock, ctx renderContext) string {
	if cmd == nil {
		return ""
	}
	ctx = normalizeRenderContext(ctx)
	var b strings.Builder
	header := cmd.command
	if cmd.status != "" {
		header += " · " + cmd.status
	}
	b.WriteString(slashCommandSelectedStyle.Render(fitLine(header, ctx.width)))
	if cmd.text != "" {
		b.WriteString("\n")
		b.WriteString(indentContent(wrapPlainText(cmd.text, contentWidth(ctx.width)), ctx.width))
	}
	if cmd.markdown != "" {
		b.WriteString("\n")
		b.WriteString(indentContent(renderMarkdownForWidth(cmd.markdown, contentWidth(ctx.width)), ctx.width))
	}
	return b.String()
}

func (r transcriptRenderer) renderSystemBlock(system *systemBlock, ctx renderContext) string {
	if system == nil || system.message == "" {
		return ""
	}
	ctx = normalizeRenderContext(ctx)
	label := systemLevelLabel(system.level)
	line := waitingStyle.Render(fitLine(label+" · "+system.message, contentWidth(ctx.width)))
	return indentContent(line, ctx.width)
}

func normalizeRenderContext(ctx renderContext) renderContext {
	if ctx.width <= 0 {
		ctx.width = getTerminalWidth()
	}
	if ctx.now.IsZero() {
		ctx.now = time.Now()
	}
	ctx.viewMode = normalizeTranscriptViewMode(ctx.viewMode)
	return ctx
}

func toolSegmentStatusParts(tool *toolCallSegment, ctx renderContext) (string, string, lipgloss.Style) {
	switch tool.status {
	case toolStatusDone:
		return "✓", toolSegmentMetaText(tool), toolDoneStyle
	case toolStatusStopped:
		return "–", " stopped" + toolSegmentMetaText(tool), waitingStyle
	case toolStatusError:
		return "✗", toolSegmentMetaText(tool), toolErrorStyle
	case toolStatusRunning:
		if tool.awaitingApproval {
			return "◇", " waiting for approval", approvalToolStyle
		}
		if !tool.startedAt.IsZero() {
			elapsed := ctx.now.Sub(tool.startedAt).Milliseconds()
			if elapsed < 0 {
				elapsed = 0
			}
			return "●", " running " + formatDuration(elapsed), toolPulseStyle
		}
		return "●", " running", toolPulseStyle
	default:
		return "○", " pending", toolEntryStyle
	}
}

func toolSegmentMetaText(tool *toolCallSegment) string {
	parts := make([]string, 0, 2)
	if tool.durationMs >= 0 {
		parts = append(parts, formatDuration(tool.durationMs))
	}
	if size := toolSegmentResultSize(tool); size != "" {
		parts = append(parts, size)
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " · ")
}

func toolSegmentResultSize(tool *toolCallSegment) string {
	source := tool.result
	if source == "" {
		source = tool.partial
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return ""
	}
	return fmt.Sprintf("%d chars", len([]rune(source)))
}

func renderToolPreviewForWidth(label, content string, style lipgloss.Style, width, maxLines int) string {
	lines := previewLines(content)
	if len(lines) == 0 {
		return ""
	}
	visible := min(len(lines), maxLines)
	var b strings.Builder
	b.WriteString(style.Render(fitLine("  │ "+label, width)))
	b.WriteString("\n")
	for _, line := range lines[:visible] {
		b.WriteString(style.Render(fitPrefixedLine("  │ ", line, width)))
		b.WriteString("\n")
	}
	if hidden := len(lines) - visible; hidden > 0 {
		b.WriteString(style.Render(fitLine(fmt.Sprintf("  │ ... %d more lines", hidden), width)))
		b.WriteString("\n")
	}
	return b.String()
}

func renderReasoningBlockForWidth(reasoning string, mode reasoningRenderMode, width int, viewMode transcriptViewMode) string {
	lines := nonEmptyLines(reasoning)
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(renderReasoningSummaryHeaderForWidth(len(lines), width))
	if normalizeTranscriptViewMode(viewMode) == transcriptViewNormal {
		return b.String()
	}
	visible := 3
	if mode == reasoningModeLive {
		visible = 5
	}
	if len(lines) < visible {
		visible = len(lines)
	}
	preview := strings.Join(lines[len(lines)-visible:], "\n")
	if rendered := renderReasoningMarkdownForWidth(preview, width); rendered != "" {
		b.WriteString("\n")
		b.WriteString(rendered)
	}
	return b.String()
}

func renderReasoningSummaryHeaderForWidth(lineCount, width int) string {
	if lineCount <= 0 {
		return ""
	}
	return reasoningHeaderStyle.Render(fitLine(fmt.Sprintf("thinking · %d lines summarized", lineCount), width))
}

func renderAssistantText(text string, width int) string {
	if !agentMarkdownFlag {
		return wrapPlainText(text, width)
	}
	return renderMarkdownForWidth(text, width)
}

func renderMarkdownForWidth(content string, width int) string {
	if content == "" {
		return ""
	}
	content = preprocessMath(content)
	renderer, _ := glamour.NewTermRenderer(
		glamour.WithStyles(transcriptMarkdownStyle),
		glamour.WithWordWrap(markdownWrapWidth(width)),
	)
	if renderer == nil {
		return wrapPlainText(content, width)
	}
	rendered, err := renderer.Render(content)
	if err != nil {
		return wrapPlainText(content, width)
	}
	return fitRenderedLines(strings.TrimSuffix(rendered, "\n"), width)
}

func renderReasoningMarkdownForWidth(content string, width int) string {
	if !agentMarkdownFlag {
		return reasoningStyle.Render(wrapPlainText(content, width))
	}
	if content == "" {
		return ""
	}
	content = preprocessMath(content)
	renderer, _ := glamour.NewTermRenderer(
		glamour.WithStyles(transcriptReasoningStyle),
		glamour.WithWordWrap(markdownWrapWidth(width)),
	)
	if renderer == nil {
		return reasoningStyle.Render(wrapPlainText(content, width))
	}
	rendered, err := renderer.Render(content)
	if err != nil {
		return reasoningStyle.Render(wrapPlainText(content, width))
	}
	return fitRenderedLines(strings.TrimSuffix(rendered, "\n"), width)
}

func markdownWrapWidth(width int) int {
	if width <= 4 {
		return 1
	}
	return width - 4
}

func wrapPlainText(text string, width int) string {
	if width <= 0 {
		width = getTerminalWidth()
	}
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = hardwrapLongLines(ansi.Wrap(lines[i], width, " "), width)
	}
	return strings.Join(lines, "\n")
}

func wrapPrefixedPlainText(prefix, text string, width int) string {
	if width <= 0 {
		width = getTerminalWidth()
	}
	if width < 12 {
		return fitLine(strings.TrimSpace(prefix), width) + "\n" + wrapPlainText(text, width)
	}
	prefixWidth := ansi.StringWidth(prefix)
	if prefixWidth >= width {
		return fitLine(prefix+strings.ReplaceAll(text, "\n", " "), width)
	}
	continuation := strings.Repeat(" ", prefixWidth)
	wrapWidth := width - prefixWidth
	sourceLines := strings.Split(text, "\n")
	out := make([]string, 0, len(sourceLines))
	for _, source := range sourceLines {
		wrapped := hardwrapLongLines(ansi.Wrap(source, wrapWidth, " "), wrapWidth)
		parts := strings.Split(wrapped, "\n")
		for i, part := range parts {
			linePrefix := continuation
			if i == 0 {
				linePrefix = prefix
			}
			out = append(out, fitLine(linePrefix+part, width))
		}
	}
	return strings.Join(out, "\n")
}

func padRenderedLines(rendered string, padding, width int) string {
	if padding <= 0 || rendered == "" {
		return rendered
	}
	prefix := strings.Repeat(" ", padding)
	lines := strings.Split(rendered, "\n")
	for i := range lines {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		lines[i] = fitLine(prefix+lines[i], width)
	}
	return strings.Join(lines, "\n")
}

func transcriptHorizontalPaddingFor(width int) int {
	return 0
}

func hardwrapLongLines(text string, width int) string {
	lines := strings.Split(text, "\n")
	for i := range lines {
		if ansi.StringWidth(lines[i]) > width {
			lines[i] = ansi.Hardwrap(lines[i], width, true)
		}
	}
	return strings.Join(lines, "\n")
}

func fitRenderedLines(rendered string, width int) string {
	lines := strings.Split(rendered, "\n")
	for i := range lines {
		lines[i] = fitLine(lines[i], width)
	}
	return strings.Join(lines, "\n")
}

func fitPrefixedLine(prefix, value string, width int) string {
	if width <= 0 {
		width = getTerminalWidth()
	}
	value = strings.ReplaceAll(value, "\n", " ")
	available := width - ansi.StringWidth(prefix)
	if available < 1 {
		return fitLine(prefix, width)
	}
	return fitLine(prefix+fitLine(value, available), width)
}

func fitLine(line string, width int) string {
	if width <= 0 {
		width = getTerminalWidth()
	}
	if ansi.StringWidth(line) <= width {
		return line
	}
	if width <= 3 {
		return ansi.Truncate(line, width, "")
	}
	return ansi.Truncate(line, width, "...")
}

func systemLevelLabel(level systemLevel) string {
	switch level {
	case systemLevelWarning:
		return "warning"
	case systemLevelError:
		return "error"
	default:
		return "info"
	}
}
