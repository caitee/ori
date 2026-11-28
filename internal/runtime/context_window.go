package runtime

import (
	"encoding/json"
	"fmt"

	"ori/internal/llm"
)

// fitContextWindow trims only the outgoing request. Reserve the current user's
// input and keep whole tool batches, even when one task takes many model calls.
func fitContextWindow(c *llm.Context, window, outputTokens int) error {
	toolTokens, err := jsonTokens(c.Tools)
	if err != nil {
		return err
	}
	remaining := window - outputTokens - textTokens(c.SystemPrompt) - toolTokens - 8
	msgs := c.Messages
	user := len(msgs) - 1
	for user >= 0 && msgs[user].MessageRole() != llm.RoleUser {
		user--
	}
	if user >= 0 {
		cost, err := messageTokens(msgs[user])
		if err != nil {
			return err
		}
		remaining -= cost
	}
	if remaining < 0 {
		return contextWindowError(window, outputTokens)
	}

	// Scan newest first so the cost of estimating old history is bounded by
	// the window. A user begins a turn and an assistant begins a tool batch.
	start := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		if i == user {
			start = i
			continue
		}
		cost, err := messageTokens(msgs[i])
		if err != nil {
			return err
		}
		if cost > remaining {
			if start == len(msgs) || user < 0 {
				return contextWindowError(window, outputTokens)
			}
			if start > user {
				c.Messages = append([]llm.Message{msgs[user]}, msgs[start:]...)
			} else {
				c.Messages = msgs[start:]
			}
			return nil
		}
		remaining -= cost
		role := msgs[i].MessageRole()
		if role == llm.RoleUser || (i > user && role == llm.RoleAssistant) {
			start = i
		}
	}
	return nil
}

// Different providers tokenize the same input differently. Estimate three
// UTF-8 bytes per token plus message framing. Count the visible payload, not
// tool Details (which can be large and never go to a provider).
func textTokens(text string) int { return (len(text) + 2) / 3 }

func jsonTokens(value any) (int, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return 0, mapRuntimeError(err, "estimate context size")
	}
	return (len(data) + 2) / 3, nil
}

func messageTokens(msg llm.Message) (int, error) {
	var content []llm.Content
	tokens := 8
	var replayTokens int
	switch m := msg.(type) {
	case llm.UserMessage:
		content = m.Content
	case llm.AssistantMessage:
		content = m.Content
		// Some providers replay their saved output instead of normalized blocks.
		replayTokens = (len(m.ProviderState) + 2) / 3
	case llm.ToolResultMessage:
		content = m.Content
		tokens += textTokens(m.ToolCallID) + textTokens(m.ToolName)
	default:
		return 0, mapRuntimeError(fmt.Errorf("unsupported message type %T", msg), "estimate context size")
	}
	payload := 0
	for _, part := range content {
		payload += 4
		switch b := part.(type) {
		case llm.TextContent:
			payload += textTokens(b.Text) + textTokens(b.Signature)
		case llm.ThinkingContent:
			payload += textTokens(b.Thinking) + textTokens(b.Signature)
		case llm.ImageContent:
			payload += textTokens(b.Data)
		case llm.ToolCallContent:
			args, err := jsonTokens(b.Arguments)
			if err != nil {
				return 0, err
			}
			payload += textTokens(b.ID) + textTokens(b.Name) + args
		}
	}
	return tokens + max(payload, replayTokens), nil
}
