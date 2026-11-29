package main

import (
	"fmt"
	"strings"
	"time"

	appcore "ori/internal/app"
	"ori/internal/llm"
	"ori/internal/runtime"
)

func (m *interactiveModel) nextBlockID(prefix string) string {
	m.nextTranscriptID++
	return fmt.Sprintf("%s-%d", prefix, m.nextTranscriptID)
}

func (m *interactiveModel) beginTranscriptPrompt(content string, ts time.Time) {
	m.transcript.appendUserBlock(m.nextBlockID("user"), content, ts)
	m.transcript.appendAssistantBlock(m.nextBlockID("assistant"), ts)
	m.active = true
	m.waiting = true
	m.responseReceived = false
	m.status = "waiting"
}

func (m *interactiveModel) appendCommandResult(input string, result *appcore.CommandResult) {
	if result == nil {
		return
	}
	if result.ResetSession || result.ClearViewport {
		m.transcript.clear()
		message := result.Text
		if message == "" {
			message = "Session reset."
		}
		m.transcript.appendSystemBlock(m.nextBlockID("system"), systemLevelInfo, message, time.Now())
		return
	}
	if result.Text == "" && result.Markdown == "" && result.Status == "" {
		return
	}
	m.transcript.appendCommandBlock(
		m.nextBlockID("command"),
		input,
		result.Text,
		result.Markdown,
		result.Status,
		time.Now(),
	)
}

func (m *interactiveModel) ensureTranscriptAssistant(ts time.Time) *assistantBlock {
	if asst := m.transcript.activeAssistant(); asst != nil {
		return asst
	}
	return m.transcript.appendAssistantBlock(m.nextBlockID("assistant"), ts)
}

func (m *interactiveModel) reduceRuntimeEvent(ev runtime.Event) bool {
	if data, ok := ev.MessageStart(); ok {
		if msg, ok := runtime.Unwrap(data.Message); ok {
			if user, ok := msg.(llm.UserMessage); ok {
				text := contentsToString(user.Content)
				display := text
				started := ev.Timestamp
				if len(m.pendingPrompts) > 0 && m.pendingPrompts[0].input == text {
					pending := m.pendingPrompts[0]
					m.pendingPrompts = m.pendingPrompts[1:]
					if pending.shown {
						return false
					}
					display = pending.display
					started = pending.submittedAt
				}
				if prior := m.transcript.activeAssistant(); prior != nil && !isTerminalAssistantStatus(prior.status) {
					prior.setFinalText(finalSourceRuntime, prior.streamedText(), ev.Timestamp)
				}
				m.beginTranscriptPrompt(display, started)
				return true
			}
		}
	}
	asst := m.ensureTranscriptAssistant(ev.Timestamp)
	if m.syncTerminalReducerStatus(asst) {
		return false
	}
	switch ev.Kind {
	case runtime.EventAgentStart, runtime.EventTurnStart:
		asst.setStatusIfNonTerminal(assistantStatusThinking)
		m.status = "thinking"
		return true

	case runtime.EventMessageUpdate:
		data, ok := ev.MessageUpdate()
		if !ok {
			return false
		}
		switch data.StreamEvent.Kind {
		case llm.StreamEventProviderTool:
			progress := data.StreamEvent.ProviderTool
			if progress == nil {
				return false
			}
			switch progress.Status {
			case "completed", "failed", "incomplete":
				asst.finishTool(progress.ID, progress.Name, progress.Status, progress.Status != "completed", ev.Timestamp)
			default:
				asst.updateTool(progress.ID, progress.Name, progress.Status, ev.Timestamp)
			}
			m.syncToolReducerStatus(asst)
			return true
		case llm.StreamEventThinkingDelta:
			asst.appendReasoningDelta(data.StreamEvent.Delta, ev.Timestamp)
			m.status = "thinking"
			return data.StreamEvent.Delta != ""
		case llm.StreamEventTextDelta:
			event := data.StreamEvent
			if event.Partial != nil && event.ContentIndex >= 0 && event.ContentIndex < len(event.Partial.Content) {
				if text, ok := event.Partial.Content[event.ContentIndex].(llm.TextContent); ok && text.Phase == "commentary" {
					return false
				}
			}
			asst.appendTextDelta(data.StreamEvent.Delta, ev.Timestamp)
			m.status = "responding"
			return data.StreamEvent.Delta != ""
		default:
			return false
		}

	case runtime.EventToolExecutionStart:
		data, ok := ev.ToolStart()
		if !ok {
			return false
		}
		asst.upsertToolStart(data.ToolCallID, data.ToolName, data.Args, ev.Timestamp)
		m.syncToolReducerStatus(asst)
		return true

	case runtime.EventToolExecUpdate:
		data, ok := ev.ToolUpdate()
		if !ok {
			return false
		}
		asst.updateTool(data.ToolCallID, data.ToolName, contentsToString(data.Partial), ev.Timestamp)
		m.syncToolReducerStatus(asst)
		return true

	case runtime.EventToolExecutionEnd:
		data, ok := ev.ToolEnd()
		if !ok {
			return false
		}
		asst.finishTool(data.ToolCallID, data.ToolName, contentsToString(data.Result), data.IsError, ev.Timestamp)
		m.syncToolReducerStatus(asst)
		return true

	case runtime.EventAgentEnd:
		data, ok := ev.AgentEnd()
		if !ok {
			return false
		}
		text, reasoning := appcore.ExtractFinalAssistant(data.Messages)
		var reason llm.StopReason
		if n := len(data.Messages); n > 0 {
			last, _ := runtime.Unwrap(data.Messages[n-1])
			if reply, ok := last.(llm.AssistantMessage); ok {
				reason = reply.StopReason
			}
		}
		return m.finalizeTranscriptAssistantAt(text, reasoning, reason, finalSourceRuntime, ev.Timestamp)
	}
	return false
}

func (m *interactiveModel) finalizeTranscriptAssistantAt(content, reasoning string, reason llm.StopReason, source finalSource, ts time.Time) bool {
	asst := m.ensureTranscriptAssistant(ts)
	if asst.status == assistantStatusError || asst.status == assistantStatusCancelled {
		return false
	}
	if reasoning != "" && !assistantHasReasoningText(asst, reasoning) {
		asst.appendReasoningDelta(reasoning, ts)
	}
	status := completedAssistantStatus(reason)
	if status != assistantStatusDone {
		// A cancellation/error reply can contain only a diagnostic even after
		// the provider has streamed text. Keep that text in its original place.
		if partial := asst.streamedText(); partial != "" && !strings.HasPrefix(content, partial) {
			if status == assistantStatusError && content != "" {
				content = partial + "\n\n" + content
			} else {
				content = partial
			}
		}
		m.pendingPrompts = nil
	}
	asst.setFinalText(source, content, ts)
	asst.finishTurn(status, ts)
	m.stopRequested = false
	m.runtimeStarted = false
	m.status = transcriptStatusString(status)
	m.active = false
	m.waiting = false
	m.responseReceived = true
	return true
}

func (m *interactiveModel) finalizeTranscriptFromOutbound(content, reasoning string, reason llm.StopReason) bool {
	asst := m.transcript.activeAssistant()
	if asst != nil && isTerminalAssistantStatus(asst.status) {
		return false
	}
	return m.finalizeTranscriptAssistantAt(content, reasoning, reason, finalSourceFallback, time.Now())
}

func (m *interactiveModel) cancelActiveAssistant() {
	if asst := m.transcript.activeAssistant(); asst != nil {
		asst.finishTurn(assistantStatusCancelled, time.Now())
	}
	m.active = false
	m.waiting = false
	m.status = "cancelled"
}

func (m *interactiveModel) syncToolReducerStatus(asst *assistantBlock) {
	if m.syncTerminalReducerStatus(asst) {
		return
	}
	if asst.hasRunningTool() {
		asst.setStatusIfNonTerminal(assistantStatusRunningTools)
		m.status = "running tools"
		return
	}
	asst.setStatusIfNonTerminal(assistantStatusThinking)
	m.status = "thinking"
}

func (m *interactiveModel) syncTerminalReducerStatus(asst *assistantBlock) bool {
	if !isTerminalAssistantStatus(asst.status) {
		return false
	}
	m.status = transcriptStatusString(asst.status)
	return true
}

func assistantHasReasoningText(asst *assistantBlock, reasoning string) bool {
	for i := range asst.segments {
		segment := asst.segments[i]
		if segment.kind == segmentKindReasoning && segment.reasoning != nil && segment.reasoning.text == reasoning {
			return true
		}
	}
	return false
}

func transcriptStatusString(status assistantStatus) string {
	switch status {
	case assistantStatusWaiting:
		return "waiting"
	case assistantStatusThinking:
		return "thinking"
	case assistantStatusResponding:
		return "responding"
	case assistantStatusRunningTools:
		return "running tools"
	case assistantStatusDone:
		return "done"
	case assistantStatusError:
		return "error"
	case assistantStatusCancelled:
		return "cancelled"
	default:
		return ""
	}
}

func transcriptFromSessionMessages(messages []appcore.SessionMessageView, ts time.Time) transcript {
	var tr transcript
	nextID := 0
	newID := func(prefix string) string {
		nextID++
		return fmt.Sprintf("%s-%d", prefix, nextID)
	}
	var currentAssistant *assistantBlock
	var started time.Time
	toolCalls := map[string]*assistantBlock{}
	ensureAssistant := func() *assistantBlock {
		if currentAssistant == nil {
			currentAssistant = tr.appendAssistantBlock(newID("assistant"), started)
		}
		return currentAssistant
	}

	for _, msg := range messages {
		eventTime := msg.Timestamp
		if eventTime.IsZero() {
			eventTime = ts
		}
		switch msg.Role {
		case "user":
			started = msg.Timestamp
			tr.appendUserBlock(newID("user"), msg.Content, eventTime)
			currentAssistant = nil
		case "assistant":
			currentAssistant = ensureAssistant()
			if msg.Reasoning != "" {
				currentAssistant.appendReasoningDelta(msg.Reasoning, eventTime)
			}
			if msg.Content != "" {
				currentAssistant.appendTextDelta(msg.Content, eventTime)
			}
			for _, call := range msg.ToolCalls {
				currentAssistant.upsertToolStart(call.ID, call.Name, call.Arguments, msg.CompletedAt)
				if call.ID != "" {
					toolCalls[call.ID] = currentAssistant
				}
			}
			currentAssistant.finishTurn(completedAssistantStatus(msg.StopReason), msg.CompletedAt)
		case "tool", "tool_result", "toolResult":
			target := toolCalls[msg.ToolCallID]
			if target == nil {
				target = currentAssistant
			}
			if target == nil {
				target = ensureAssistant()
			}
			target.finishTool(msg.ToolCallID, msg.Name, msg.Content, msg.IsError, msg.CompletedAt)
			if target.completedAt.Before(msg.CompletedAt) {
				target.completedAt = msg.CompletedAt
			}
			if !isTerminalAssistantStatus(target.status) {
				target.status = assistantStatusDone
			}
		default:
			message := msg.Content
			if msg.Role != "" {
				message = msg.Role + ": " + message
			}
			tr.appendSystemBlock(newID("system"), systemLevelInfo, message, ts)
			currentAssistant = nil
		}
	}
	tr.activeAssistantID = ""
	return tr
}

func completedAssistantStatus(reason llm.StopReason) assistantStatus {
	switch reason {
	case llm.StopReasonAborted:
		return assistantStatusCancelled
	case llm.StopReasonError:
		return assistantStatusError
	default:
		return assistantStatusDone
	}
}
