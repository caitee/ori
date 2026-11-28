package protocol

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"ori/internal/llm"
)

func chatRequest(model llm.Model, c llm.Context, opts llm.StreamOptions, origin json.RawMessage) (object, error) {
	messages := make([]object, 0, len(c.Messages)+1)
	if c.SystemPrompt != "" {
		messages = append(messages, object{"role": "system", "content": c.SystemPrompt})
	}
	var toolImages []llm.Content
	for i, msg := range c.Messages {
		switch m := msg.(type) {
		case llm.UserMessage:
			messages = append(messages, object{"role": "user", "content": openAIContent(m.Content, false)})
		case llm.AssistantMessage:
			text := plain(m.Content)
			row := object{"role": "assistant", "content": text}
			var calls []object
			var reasoning strings.Builder
			for _, part := range m.Content {
				switch b := part.(type) {
				case llm.ToolCallContent:
					args, err := arguments(b)
					if err != nil {
						return nil, err
					}
					calls = append(calls, object{"id": b.ID, "type": "function", "function": object{"name": b.Name, "arguments": args}})
				case llm.ThinkingContent:
					if canReplayThinking(m, model, origin) {
						reasoning.WriteString(b.Thinking)
					}
				}
			}
			if len(calls) > 0 {
				row["tool_calls"] = calls
			}
			if reasoning.Len() > 0 {
				row["reasoning_content"] = reasoning.String()
			}
			if text != "" || len(calls) > 0 {
				messages = append(messages, row)
			}
		case llm.ToolResultMessage:
			messages = append(messages, object{"role": "tool", "tool_call_id": m.ToolCallID, "content": plain(m.Content)})
			// Chat accepts images in user messages. Keep all tool replies together
			// before attaching their images, including when the model calls several tools.
			for _, part := range m.Content {
				if img, ok := part.(llm.ImageContent); ok {
					toolImages = append(toolImages, llm.TextContent{Text: fmt.Sprintf("Image from tool call %q:", m.ToolCallID)}, img)
				}
			}
			if len(toolImages) > 0 {
				if i+1 < len(c.Messages) && c.Messages[i+1].MessageRole() == llm.RoleToolResult {
					continue
				}
				messages = append(messages, object{"role": "user", "content": openAIContent(toolImages, false)})
				toolImages = nil
			}
		}
	}
	body := object{"messages": messages, "stream_options": object{"include_usage": true}}
	if opts.MaxTokens > 0 {
		body["max_completion_tokens"] = opts.MaxTokens
	}
	if opts.Temperature > 0 {
		body["temperature"] = opts.Temperature
	}
	if reasoningEnabled(opts) {
		body["reasoning_effort"] = opts.Reasoning
	}
	if len(c.Tools) > 0 {
		defs := make([]object, 0, len(c.Tools))
		for _, t := range c.Tools {
			defs = append(defs, object{"type": "function", "function": functionDef(t)})
		}
		body["tools"] = defs
	}
	return body, nil
}

func functionDef(t llm.Tool) object {
	return object{"name": t.Name, "description": t.Description, "parameters": t.Parameters}
}

func openAIContent(blocks []llm.Content, responses bool) any {
	parts := make([]object, 0, len(blocks))
	hasImage := false
	for _, part := range blocks {
		switch b := part.(type) {
		case llm.TextContent:
			kind := "text"
			if responses {
				kind = "input_text"
			}
			parts = append(parts, object{"type": kind, "text": b.Text})
		case llm.ImageContent:
			hasImage = true
			if responses {
				parts = append(parts, object{"type": "input_image", "image_url": imageURL(b)})
			} else {
				parts = append(parts, object{"type": "image_url", "image_url": object{"url": imageURL(b)}})
			}
		}
	}
	if !hasImage {
		return plain(blocks)
	}
	return parts
}

type openAIUsage struct {
	Input         int `json:"input_tokens"`
	Output        int `json:"output_tokens"`
	Prompt        int `json:"prompt_tokens"`
	Completion    int `json:"completion_tokens"`
	PromptDetails struct {
		Cached int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails struct {
		Cached int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (s *stream) chatEvent(data []byte) (bool, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return true, nil
	}
	var event struct {
		ID      string
		Error   *apiError
		Usage   *openAIUsage
		Choices []struct {
			Index  int
			Finish string `json:"finish_reason"`
			Delta  struct {
				Content, Refusal, Reasoning string
				ReasoningContent            string `json:"reasoning_content"`
				Calls                       []struct {
					Index    int
					ID       string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			}
		}
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return false, err
	}
	if event.Error != nil {
		return false, event.Error
	}
	if event.ID != "" {
		s.message.ResponseID = event.ID
	}
	if u := event.Usage; u != nil {
		s.message.Usage = llm.Usage{Input: u.Prompt, Output: u.Completion, CacheRead: u.PromptDetails.Cached}
	}
	for _, choice := range event.Choices {
		if choice.Index != 0 {
			continue
		}
		d := choice.Delta
		if v := cmp.Or(d.ReasoningContent, d.Reasoning); v != "" {
			if err := s.delta(s.open(blockKey{kind: thinkingBlock}), v); err != nil {
				return false, err
			}
		}
		if v := cmp.Or(d.Content, d.Refusal); v != "" {
			if err := s.delta(s.open(blockKey{kind: textBlock}), v); err != nil {
				return false, err
			}
		}
		for _, call := range d.Calls {
			b := s.open(blockKey{kind: toolBlock, index: call.Index})
			b.id += call.ID
			b.name += call.Function.Name
			if err := s.delta(b, call.Function.Arguments); err != nil {
				return false, err
			}
		}
		switch choice.Finish {
		case "":
		case "stop":
			s.reason = llm.StopReasonStop
			for _, b := range s.ordered {
				if b.key.kind == toolBlock {
					s.reason = llm.StopReasonToolUse
					break
				}
			}
		case "tool_calls":
			s.reason = llm.StopReasonToolUse
		case "length":
			s.reason = llm.StopReasonLength
		default:
			return false, fmt.Errorf("chat generation stopped: %s", choice.Finish)
		}
	}
	return false, nil
}
