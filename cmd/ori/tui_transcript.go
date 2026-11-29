package main

import (
	"strings"
	"time"
)

type blockKind int

const (
	blockKindUser blockKind = iota
	blockKindAssistant
	blockKindCommand
	blockKindSystem
)

type assistantStatus int

const (
	assistantStatusWaiting assistantStatus = iota
	assistantStatusThinking
	assistantStatusResponding
	assistantStatusRunningTools
	assistantStatusDone
	assistantStatusError
	assistantStatusCancelled
)

type segmentKind int

const (
	segmentKindReasoning segmentKind = iota
	segmentKindText
	segmentKindTool
)

type toolStatus int

const (
	toolStatusPending toolStatus = iota
	toolStatusRunning
	toolStatusDone
	toolStatusError
	toolStatusStopped
)

type finalSource int

const (
	finalSourceNone finalSource = iota
	finalSourceRuntime
	finalSourceFallback
)

type systemLevel int

const (
	systemLevelInfo systemLevel = iota
	systemLevelWarning
	systemLevelError
)

type focusArea int

const (
	focusInput focusArea = iota
	focusTranscript
	focusOverlay
)

type transcript struct {
	blocks            []block
	activeAssistantID string
	focus             focusArea
}

type block struct {
	kind      blockKind
	id        string
	createdAt time.Time

	user      *userBlock
	assistant *assistantBlock
	command   *commandBlock
	system    *systemBlock
}

type userBlock struct {
	id        string
	content   string
	createdAt time.Time
}

type assistantBlock struct {
	id          string
	status      assistantStatus
	segments    []assistantSegment
	createdAt   time.Time
	completedAt time.Time
	finalText   string
	finalSource finalSource
}

type assistantSegment struct {
	kind      segmentKind
	createdAt time.Time
	updatedAt time.Time

	reasoning *reasoningSegment
	text      *textSegment
	tool      *toolCallSegment
}

type reasoningSegment struct {
	text string
}

type textSegment struct {
	text string
}

type toolCallSegment struct {
	id         string
	name       string
	args       map[string]any
	status     toolStatus
	partial    string
	result     string
	durationMs int64
	startedAt  time.Time
	endedAt    time.Time
	lastUpdate time.Time
	expanded   bool
	orphan     bool
	// awaitingApproval is set while the user decides whether the call may run.
	awaitingApproval bool
}

type commandBlock struct {
	id        string
	command   string
	text      string
	markdown  string
	status    string
	createdAt time.Time
}

type systemBlock struct {
	id        string
	level     systemLevel
	message   string
	createdAt time.Time
}

func (tr *transcript) clear() {
	tr.blocks = nil
	tr.activeAssistantID = ""
	tr.focus = focusInput
}

func (tr *transcript) appendUserBlock(id, text string, createdAt time.Time) *userBlock {
	user := &userBlock{id: id, content: text, createdAt: createdAt}
	tr.blocks = append(tr.blocks, block{
		kind:      blockKindUser,
		id:        id,
		createdAt: createdAt,
		user:      user,
	})
	return user
}

func (tr *transcript) appendAssistantBlock(id string, createdAt time.Time) *assistantBlock {
	assistant := &assistantBlock{
		id:        id,
		status:    assistantStatusWaiting,
		createdAt: createdAt,
	}
	tr.blocks = append(tr.blocks, block{
		kind:      blockKindAssistant,
		id:        id,
		createdAt: createdAt,
		assistant: assistant,
	})
	tr.activeAssistantID = id
	return assistant
}

func (tr *transcript) appendCommandBlock(id, command string, text, markdown, status string, createdAt time.Time) *commandBlock {
	commandBlock := &commandBlock{
		id:        id,
		command:   command,
		text:      text,
		markdown:  markdown,
		status:    status,
		createdAt: createdAt,
	}
	tr.blocks = append(tr.blocks, block{
		kind:      blockKindCommand,
		id:        id,
		createdAt: createdAt,
		command:   commandBlock,
	})
	return commandBlock
}

func (tr *transcript) appendSystemBlock(id string, level systemLevel, message string, createdAt time.Time) *systemBlock {
	system := &systemBlock{
		id:        id,
		level:     level,
		message:   message,
		createdAt: createdAt,
	}
	tr.blocks = append(tr.blocks, block{
		kind:      blockKindSystem,
		id:        id,
		createdAt: createdAt,
		system:    system,
	})
	return system
}

func (tr *transcript) activeAssistant() *assistantBlock {
	if tr.activeAssistantID == "" {
		return nil
	}
	for i := len(tr.blocks) - 1; i >= 0; i-- {
		if tr.blocks[i].kind == blockKindAssistant && tr.blocks[i].id == tr.activeAssistantID {
			return tr.blocks[i].assistant
		}
	}
	return nil
}

func (a *assistantBlock) appendReasoningDelta(delta string, ts time.Time) {
	if delta == "" {
		return
	}
	a.setStatusIfNonTerminal(assistantStatusThinking)
	if len(a.segments) > 0 {
		last := &a.segments[len(a.segments)-1]
		if last.kind == segmentKindReasoning && last.reasoning != nil {
			last.reasoning.text += delta
			last.updatedAt = ts
			return
		}
	}
	a.segments = append(a.segments, assistantSegment{
		kind:      segmentKindReasoning,
		createdAt: ts,
		updatedAt: ts,
		reasoning: &reasoningSegment{text: delta},
	})
}

func (a *assistantBlock) appendTextDelta(delta string, ts time.Time) {
	if delta == "" {
		return
	}
	a.setStatusIfNonTerminal(assistantStatusResponding)
	if len(a.segments) > 0 {
		last := &a.segments[len(a.segments)-1]
		if last.kind == segmentKindText && last.text != nil {
			last.text.text += delta
			last.updatedAt = ts
			return
		}
	}
	a.segments = append(a.segments, assistantSegment{
		kind:      segmentKindText,
		createdAt: ts,
		updatedAt: ts,
		text:      &textSegment{text: delta},
	})
}

func (a *assistantBlock) streamedText() string {
	var builder strings.Builder
	for i := range a.segments {
		if a.segments[i].kind == segmentKindText && a.segments[i].text != nil {
			builder.WriteString(a.segments[i].text.text)
		}
	}
	return builder.String()
}

func (a *assistantBlock) setFinalText(source finalSource, final string, ts time.Time) {
	a.applyFinalText(final, ts)
	a.finalText = a.streamedText()
	a.finalSource = source
	a.setStatusIfNonTerminal(assistantStatusDone)
	a.completedAt = ts
}

// applyFinalText reconciles the authoritative final reply with streamed text.
// final is either the whole turn's text or only the closing answer after the
// last tool call; text streamed before tool calls is kept in place either way.
func (a *assistantBlock) applyFinalText(final string, ts time.Time) {
	streamed := a.streamedText()
	if final == "" || strings.HasPrefix(streamed, final) {
		return
	}
	answer := a.answerSegment()
	if rest, ok := strings.CutPrefix(final, streamed); ok && streamed != "" {
		if answer != nil {
			answer.text.text += rest
			answer.updatedAt = ts
			return
		}
		final = rest
	} else if answer != nil {
		if !strings.HasPrefix(answer.text.text, final) {
			answer.text.text = final
			answer.updatedAt = ts
		}
		return
	}
	a.segments = append(a.segments, assistantSegment{
		kind:      segmentKindText,
		createdAt: ts,
		updatedAt: ts,
		text:      &textSegment{text: final},
	})
}

// answerSegment returns the last text segment after the last tool call.
func (a *assistantBlock) answerSegment() *assistantSegment {
	for i := len(a.segments) - 1; i >= 0; i-- {
		seg := &a.segments[i]
		if seg.kind == segmentKindTool {
			return nil
		}
		if seg.kind == segmentKindText && seg.text != nil {
			return seg
		}
	}
	return nil
}

func (a *assistantBlock) upsertToolStart(id, name string, args map[string]any, startedAt time.Time) *toolCallSegment {
	if id != "" {
		if tool, segmentIndex := a.findToolSegment(id, name); tool != nil {
			wasSettled := isSettledToolStatus(tool.status)
			tool.name = firstNonEmpty(name, tool.name)
			tool.args = cloneToolArgs(args)
			tool.startedAt = startedAt
			tool.orphan = false
			if !tool.endedAt.IsZero() {
				tool.durationMs = tool.endedAt.Sub(startedAt).Milliseconds()
			}
			if !wasSettled {
				tool.lastUpdate = startedAt
				a.touchSegment(segmentIndex, startedAt)
				tool.status = toolStatusRunning
				a.setStatusIfNonTerminal(assistantStatusRunningTools)
			}
			return tool
		}
	}
	return a.appendToolStart(id, name, args, startedAt, false)
}

func (a *assistantBlock) appendToolStart(id, name string, args map[string]any, startedAt time.Time, orphan bool) *toolCallSegment {
	tool := &toolCallSegment{
		id:         id,
		name:       name,
		args:       cloneToolArgs(args),
		status:     toolStatusRunning,
		startedAt:  startedAt,
		lastUpdate: startedAt,
		orphan:     orphan,
	}
	a.segments = append(a.segments, assistantSegment{
		kind:      segmentKindTool,
		createdAt: startedAt,
		updatedAt: startedAt,
		tool:      tool,
	})
	a.setStatusIfNonTerminal(assistantStatusRunningTools)
	return tool
}

func (a *assistantBlock) updateTool(id, name, partial string, updatedAt time.Time) *toolCallSegment {
	tool, segmentIndex := a.findToolSegment(id, name)
	if tool == nil {
		tool = a.appendToolStart(id, name, nil, updatedAt, true)
		segmentIndex = len(a.segments) - 1
	}
	wasSettled := isSettledToolStatus(tool.status)
	tool.name = firstNonEmpty(name, tool.name)
	tool.partial = partial
	tool.lastUpdate = updatedAt
	if tool.status == toolStatusPending {
		tool.status = toolStatusRunning
	}
	a.touchSegment(segmentIndex, updatedAt)
	if !wasSettled {
		a.setStatusIfNonTerminal(assistantStatusRunningTools)
	}
	return tool
}

func (a *assistantBlock) finishTool(id, name, result string, isError bool, endedAt time.Time) *toolCallSegment {
	tool, segmentIndex := a.findToolSegment(id, name)
	if tool == nil {
		tool = a.appendToolStart(id, name, nil, endedAt, true)
		segmentIndex = len(a.segments) - 1
	}
	tool.name = firstNonEmpty(name, tool.name)
	tool.result = result
	tool.endedAt = endedAt
	tool.lastUpdate = endedAt
	if isError {
		tool.status = toolStatusError
	} else {
		tool.status = toolStatusDone
	}
	if !tool.startedAt.IsZero() {
		tool.durationMs = endedAt.Sub(tool.startedAt).Milliseconds()
	}
	a.touchSegment(segmentIndex, endedAt)
	if !a.hasRunningTool() {
		a.setStatusIfNonTerminal(assistantStatusThinking)
	}
	return tool
}

func (a *assistantBlock) touchSegment(index int, ts time.Time) {
	if index >= 0 && index < len(a.segments) {
		a.segments[index].updatedAt = ts
	}
}

// finishTurn freezes any unconfirmed tool calls when their enclosing turn stops.
func (a *assistantBlock) finishTurn(status assistantStatus, at time.Time) {
	a.status = status
	a.completedAt = at
	if status != assistantStatusError && status != assistantStatusCancelled {
		return
	}
	for i := range a.segments {
		call := a.segments[i].tool
		if call == nil || isSettledToolStatus(call.status) {
			continue
		}
		call.status = toolStatusStopped
		call.endedAt = at
		if !at.IsZero() && !call.startedAt.IsZero() {
			call.durationMs = at.Sub(call.startedAt).Milliseconds()
		}
	}
}

func (a *assistantBlock) setStatusIfNonTerminal(status assistantStatus) {
	if isTerminalAssistantStatus(a.status) {
		return
	}
	a.status = status
}

func isTerminalAssistantStatus(status assistantStatus) bool {
	switch status {
	case assistantStatusDone, assistantStatusError, assistantStatusCancelled:
		return true
	default:
		return false
	}
}

func isSettledToolStatus(status toolStatus) bool {
	return status == toolStatusDone || status == toolStatusError || status == toolStatusStopped
}

func (a *assistantBlock) findTool(id, name string) *toolCallSegment {
	tool, _ := a.findToolSegment(id, name)
	return tool
}

func (a *assistantBlock) findToolSegment(id, name string) (*toolCallSegment, int) {
	if id != "" {
		for i := range a.segments {
			tool := a.segments[i].tool
			if a.segments[i].kind == segmentKindTool && tool != nil && tool.id == id {
				return tool, i
			}
		}
		return nil, -1
	}
	if name != "" {
		for i := len(a.segments) - 1; i >= 0; i-- {
			tool := a.segments[i].tool
			if a.segments[i].kind == segmentKindTool && tool != nil && tool.name == name && tool.status == toolStatusRunning {
				return tool, i
			}
		}
		for i := len(a.segments) - 1; i >= 0; i-- {
			tool := a.segments[i].tool
			if a.segments[i].kind == segmentKindTool && tool != nil && tool.name == name {
				return tool, i
			}
		}
	}
	return nil, -1
}

func (a *assistantBlock) awaitingApproval() bool {
	for _, seg := range a.segments {
		if seg.tool != nil && seg.tool.status == toolStatusRunning && seg.tool.awaitingApproval {
			return true
		}
	}
	return false
}

func (a *assistantBlock) hasRunningTool() bool {
	for i := range a.segments {
		tool := a.segments[i].tool
		if a.segments[i].kind == segmentKindTool && tool != nil && tool.status == toolStatusRunning {
			return true
		}
	}
	return false
}

// turnDuration uses whole seconds so the status line stays still between ticks.
func turnDuration(d time.Duration) string {
	return max(time.Duration(0), d.Truncate(time.Second)).String()
}

func (a *assistantBlock) keepTiming() bool {
	if a.createdAt.IsZero() || a.completedAt.IsZero() || a.completedAt.Before(a.createdAt) {
		return false
	}
	return a.status == assistantStatusCancelled || a.status == assistantStatusError || a.status == assistantStatusDone && a.completedAt.Sub(a.createdAt) > time.Minute
}

func (a *assistantBlock) timingSummary() string {
	label := "Worked for "
	switch a.status {
	case assistantStatusError:
		label = "Failed after "
	case assistantStatusCancelled:
		label = "Stopped after "
	}
	return label + turnDuration(a.completedAt.Sub(a.createdAt)) + " · " + a.completedAt.Local().Format("15:04")
}
