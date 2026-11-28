package session

import (
	"log/slog"
	"slices"

	"ori/internal/llm"
)

// FromAssistant preserves the provider metadata and the positions of tool calls.
func FromAssistant(m llm.AssistantMessage) Message {
	var textBlocks []llm.Content
	var toolCalls []ToolCall
	for index, block := range m.Content {
		switch b := block.(type) {
		case llm.ToolCallContent:
			if m.StopReason == llm.StopReasonAborted || m.StopReason == llm.StopReasonError {
				continue
			}
			toolCalls = append(toolCalls, ToolCall{
				Position:  &index,
				ID:        b.ID,
				Name:      b.Name,
				Arguments: b.Arguments,
			})
		default:
			textBlocks = append(textBlocks, block)
		}
	}

	msg := Message{
		Role:             "assistant",
		API:              m.API,
		Provider:         m.Provider,
		Model:            m.Model,
		ToolCalls:        toolCalls,
		StopReason:       string(m.StopReason),
		ErrorMessage:     m.ErrorMessage,
		ResponseID:       m.ResponseID,
		ProviderState:    m.ProviderState,
		IncompleteReason: m.IncompleteReason,
	}
	msg.Timestamp = m.Timestamp
	msg.Content = textBlocks
	return msg
}

// FromToolResult records a correlated tool reply.
func FromToolResult(m llm.ToolResultMessage) Message {
	return Message{Role: "tool", Timestamp: m.Timestamp, Content: m.Content, ToolCallID: m.ToolCallID, Name: m.ToolName, IsError: m.IsError}
}

// LLMMessages restores model history and closes incomplete tool batches.
func (sess *Session) LLMMessages() []llm.Message {
	out := make([]llm.Message, 0, len(sess.Messages))
	var pending []ToolCall
	var received map[string]bool
	finishBatch := func() {
		for _, call := range pending {
			if !received[call.ID] {
				out = append(out, llm.ToolResultMessage{
					ToolCallID: call.ID, ToolName: call.Name, IsError: true,
					Content: []llm.Content{llm.TextContent{Text: "The session was interrupted before this tool result was recorded. Its outcome is unknown."}},
				})
			}
		}
		pending, received = nil, nil
	}
	for _, m := range sess.Messages {
		if len(pending) > 0 && m.Role != "tool" {
			finishBatch()
		}
		switch m.Role {
		case "user":
			out = append(out, llm.UserMessage{
				Content:   m.Content,
				Timestamp: m.Timestamp,
			})
		case "assistant":
			pending = m.ToolCalls
			if len(pending) > 0 {
				received = make(map[string]bool, len(pending))
			}
			content := slices.Clone([]llm.Content(m.Content))
			for _, tc := range m.ToolCalls {
				// Older session files omitted empty argument objects.
				if tc.Arguments == nil {
					tc.Arguments = map[string]any{}
				}
				pos := len(content)
				if tc.Position != nil && *tc.Position >= 0 && *tc.Position <= pos {
					pos = *tc.Position
				}
				content = slices.Insert[[]llm.Content, llm.Content](content, pos, llm.ToolCallContent{
					ID:        tc.ID,
					Name:      tc.Name,
					Arguments: tc.Arguments,
				})
			}
			stop := llm.StopReasonStop
			if m.StopReason != "" {
				stop = llm.StopReason(m.StopReason)
			} else if len(m.ToolCalls) > 0 {
				stop = llm.StopReasonToolUse
			}
			out = append(out, llm.AssistantMessage{
				Content:          content,
				StopReason:       stop,
				API:              m.API,
				Provider:         m.Provider,
				Model:            m.Model,
				Timestamp:        m.Timestamp,
				ErrorMessage:     m.ErrorMessage,
				ResponseID:       m.ResponseID,
				ProviderState:    m.ProviderState,
				IncompleteReason: m.IncompleteReason,
			})
		case "tool":
			if received != nil {
				received[m.ToolCallID] = true
			}
			out = append(out, llm.ToolResultMessage{
				ToolCallID: m.ToolCallID,
				ToolName:   m.Name,
				IsError:    m.IsError,
				Content:    m.Content,
				Timestamp:  m.Timestamp,
			})
		default:
			slog.Debug("messagesFromSession: skipping unknown role", "role", m.Role)
		}
	}
	finishBatch()
	return out
}
