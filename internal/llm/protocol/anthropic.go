package protocol

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"

	"ori/internal/llm"
)

func anthropicParts(content []llm.Content) []object {
	var parts []object
	for _, part := range content {
		switch b := part.(type) {
		case llm.TextContent:
			if b.Text != "" {
				parts = append(parts, object{"type": "text", "text": b.Text})
			}
		case llm.ImageContent:
			parts = append(parts, object{"type": "image", "source": object{"type": "base64", "media_type": b.MimeType, "data": b.Data}})
		}
	}
	return parts
}

func anthropicRequest(model llm.Model, c llm.Context, opts llm.StreamOptions, origin json.RawMessage) (object, error) {
	type message struct {
		Role    string   `json:"role"`
		Content []object `json:"content"`
	}
	messages := make([]message, 0, len(c.Messages))
	for _, msg := range c.Messages {
		var parts []object
		role := "user"
		switch m := msg.(type) {
		case llm.UserMessage:
			parts = anthropicParts(m.Content)
		case llm.ToolResultMessage:
			payload := anthropicParts(m.Content)
			if payload == nil {
				payload = []object{}
			}
			parts = []object{{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": payload, "is_error": m.IsError}}
		case llm.AssistantMessage:
			role = "assistant"
			for _, part := range m.Content {
				switch b := part.(type) {
				case llm.TextContent:
					if b.Text != "" {
						parts = append(parts, object{"type": "text", "text": b.Text})
					}
				case llm.ToolCallContent:
					input := b.Arguments
					if input == nil {
						input = object{}
					}
					parts = append(parts, object{"type": "tool_use", "id": b.ID, "name": b.Name, "input": input})
				case llm.ThinkingContent:
					if b.Signature == "" || !canReplayThinking(m, model, origin) {
						continue
					}
					if b.Redacted {
						parts = append(parts, object{"type": "redacted_thinking", "data": b.Signature})
					} else {
						parts = append(parts, object{"type": "thinking", "thinking": b.Thinking, "signature": b.Signature})
					}
				}
			}
		}
		if len(parts) == 0 {
			continue
		}
		// All results for a parallel batch belong to the same user message.
		if n := len(messages); n > 0 && messages[n-1].Role == role {
			messages[n-1].Content = append(messages[n-1].Content, parts...)
		} else {
			messages = append(messages, message{role, parts})
		}
	}
	limit := cmp.Or(opts.MaxTokens, model.MaxTokens, 4096)
	body := object{"messages": messages, "max_tokens": limit}
	if c.SystemPrompt != "" {
		body["system"] = c.SystemPrompt
	}
	if reasoningEnabled(opts) {
		budget := 4096
		switch opts.Reasoning {
		case "low", "minimal":
			budget = 1024
		case "high", "xhigh":
			budget = 8192
		}
		budget = min(budget, limit-1)
		if budget < 1024 {
			return nil, errors.New("Anthropic thinking requires max_tokens greater than 1024")
		}
		body["thinking"] = object{"type": "enabled", "budget_tokens": budget}
	} else if opts.Temperature > 0 {
		body["temperature"] = opts.Temperature
	}
	if len(c.Tools) > 0 {
		defs := make([]object, 0, len(c.Tools))
		for _, t := range c.Tools {
			defs = append(defs, object{"name": t.Name, "description": t.Description, "input_schema": t.Parameters})
		}
		body["tools"] = defs
	}
	return body, nil
}

type anthropicUsage struct {
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
}

func (s *stream) anthropicEvent(data []byte) (bool, error) {
	var event struct {
		Type    string
		Index   int
		Error   apiError
		Message struct {
			ID    string
			Usage anthropicUsage
		}
		Usage anthropicUsage
		Block struct {
			Type, ID, Name, Text, Thinking, Signature, Data string
			Input                                           json.RawMessage
		} `json:"content_block"`
		Delta struct {
			Type, Text, Thinking, Signature string
			Input                           string `json:"partial_json"`
			Stop                            string `json:"stop_reason"`
		}
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return false, err
	}
	switch event.Type {
	case "error":
		return false, &event.Error
	case "message_start":
		s.message.ResponseID = event.Message.ID
		u := event.Message.Usage
		s.message.Usage = llm.Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}
	case "content_block_start":
		v := event.Block
		switch v.Type {
		case "text":
			return false, s.delta(s.open(blockKey{textBlock, event.Index, 0}), v.Text)
		case "thinking", "redacted_thinking":
			b := s.open(blockKey{thinkingBlock, event.Index, 0})
			b.signature = cmp.Or(v.Signature, v.Data)
			b.redacted = v.Type == "redacted_thinking"
			return false, s.delta(b, v.Thinking)
		case "tool_use":
			b := s.open(blockKey{toolBlock, event.Index, 0})
			b.id = v.ID
			b.name = v.Name
			if len(v.Input) > 0 && string(v.Input) != "{}" {
				return false, s.delta(b, string(v.Input))
			}
		}
	case "content_block_delta":
		d := event.Delta
		var k blockKind
		var value string
		switch d.Type {
		case "text_delta":
			k = textBlock
			value = d.Text
		case "thinking_delta", "signature_delta":
			k = thinkingBlock
			value = d.Thinking
		case "input_json_delta":
			k = toolBlock
			value = d.Input
		default:
			return false, nil
		}
		b := s.blocks[blockKey{k, event.Index, 0}]
		if b == nil {
			return false, errors.New("delta before content_block_start")
		}
		b.signature += d.Signature
		return false, s.delta(b, value)
	case "content_block_stop":
		for _, k := range []blockKind{textBlock, thinkingBlock, toolBlock} {
			if b := s.blocks[blockKey{k, event.Index, 0}]; b != nil {
				if k == toolBlock && b.value.Len() == 0 {
					b.value.WriteString("{}")
				}
				if k == toolBlock && !json.Valid([]byte(b.value.String())) {
					return false, nil
				} // max_tokens may truncate JSON
				return false, s.end(b)
			}
		}
	case "message_delta":
		s.message.Usage.Output = event.Usage.Output
		switch event.Delta.Stop {
		case "end_turn", "stop_sequence":
			s.reason = llm.StopReasonStop
		case "max_tokens", "model_context_window_exceeded":
			s.reason = llm.StopReasonLength
		case "tool_use":
			s.reason = llm.StopReasonToolUse
		default:
			return false, fmt.Errorf("messages generation stopped: %s", event.Delta.Stop)
		}
	case "message_stop":
		return true, nil
	}
	return false, nil
}
