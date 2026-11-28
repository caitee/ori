package protocol

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ori/internal/llm"
)

// request keeps a full local replay even when the endpoint stores
// responses. That replay is also the fallback if a stored ID expires.
func (hosted ResponsesOptions) request(model llm.Model, c llm.Context, opts llm.StreamOptions, s *stream, origin string) (object, error) {
	input := make([]any, 0, len(c.Messages))
	var previousID string
	var previousEnd int
	prefix := sha256.New()
	hashItems := func(items []any) error {
		for _, item := range items {
			if err := json.NewEncoder(prefix).Encode(item); err != nil {
				return err
			}
		}
		return nil
	}
	for _, msg := range c.Messages {
		start := len(input)
		switch m := msg.(type) {
		case llm.UserMessage:
			input = append(input, object{"role": "user", "content": openAIContent(m.Content, true)})
		case llm.ToolResultMessage:
			input = append(input, object{"type": "function_call_output", "call_id": m.ToolCallID, "output": openAIContent(m.Content, true)})
		case llm.AssistantMessage:
			var state responseReplay
			same := sameModel(m, model)
			if same && len(m.ProviderState) != 0 {
				if err := json.Unmarshal(m.ProviderState, &state); err != nil {
					return nil, fmt.Errorf("read response history: %w", err)
				}
				same = state.Origin == origin
			}
			if same && state.ContentHash != "" && state.ContentHash == contentHash(m.Content) {
				for _, item := range state.Output {
					input = append(input, item)
				}
				if hosted.Store && m.ResponseID != "" && state.Stored && state.InputHash == hex.EncodeToString(prefix.Sum(nil)) {
					previousID, previousEnd = m.ResponseID, len(input)
				}
			} else {
				items, err := assistantInput(m.Content)
				if err != nil {
					return nil, err
				}
				input = append(input, items...)
			}
		}
		if hosted.Store {
			if err := hashItems(input[start:]); err != nil {
				return nil, err
			}
		}
	}
	s.responses = &responseStream{items: make(map[int]json.RawMessage), phases: make(map[int]string), hosted: make(map[string]string)}
	s.responses.replay.Origin = origin
	s.responses.replay.Stored = hosted.Store
	if hosted.Store {
		s.responses.replay.InputHash = hex.EncodeToString(prefix.Sum(nil))
	}
	body := object{"input": input, "store": hosted.Store, "include": []string{"reasoning.encrypted_content"}}
	if previousID != "" {
		s.responses.fullInput = input
		body["input"] = input[previousEnd:]
		body["previous_response_id"] = previousID
	}
	if c.SystemPrompt != "" {
		body["instructions"] = c.SystemPrompt
	}
	if opts.MaxTokens > 0 {
		body["max_output_tokens"] = opts.MaxTokens
	}
	if opts.Temperature > 0 {
		body["temperature"] = opts.Temperature
	}
	if reasoningEnabled(opts) {
		body["reasoning"] = object{"effort": opts.Reasoning, "summary": "auto"}
	}
	defs := make([]object, 0, len(c.Tools)+2)
	for _, t := range c.Tools {
		d := functionDef(t)
		d["type"] = "function"
		d["strict"] = false
		defs = append(defs, d)
	}
	if hosted.WebSearch {
		defs = append(defs, object{"type": "web_search"})
	}
	if len(hosted.VectorStoreIDs) > 0 {
		defs = append(defs, object{"type": "file_search", "vector_store_ids": hosted.VectorStoreIDs})
	}
	if len(defs) > 0 {
		body["tools"] = defs
	}
	return body, nil
}

type responseReplay struct {
	Origin      string            `json:"origin"`
	Stored      bool              `json:"stored,omitempty"`
	InputHash   string            `json:"input_hash,omitempty"`
	ContentHash string            `json:"content_hash"`
	Output      []json.RawMessage `json:"output"`
}

// responseStream is private to one HTTP generation; only replay is persisted.
type responseStream struct {
	replay    responseReplay
	items     map[int]json.RawMessage
	phases    map[int]string
	hosted    map[string]string
	fullInput []any
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func contentHash(content []llm.Content) string {
	if len(content) == 0 {
		content = nil
	}
	data, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	return digestBytes(data)
}

// Rebuild portable history. Opaque reasoning is replayed only from verified provider state.
func assistantInput(parts []llm.Content) ([]any, error) {
	var items []any
	for _, part := range parts {
		switch b := part.(type) {
		case llm.TextContent:
			if b.Text != "" {
				item := object{"role": "assistant", "content": b.Text}
				if b.Phase != "" {
					item["phase"] = b.Phase
				}
				items = append(items, item)
			}
		case llm.ToolCallContent:
			args, err := arguments(b)
			if err != nil {
				return nil, err
			}
			items = append(items, object{"type": "function_call", "call_id": b.ID, "name": b.Name, "arguments": args})
		}
	}
	return items, nil
}

func (s *stream) hostedProgress(id, name, status string) {
	if id == "" || status == "" || s.responses.hosted[id] == status {
		return
	}
	s.responses.hosted[id] = status
	s.emit(llm.StreamEvent{Kind: llm.StreamEventProviderTool, ProviderTool: &llm.ProviderToolUpdate{ID: id, Name: name, Status: status}})
}

type responseAnnotation struct {
	Type string
	llm.Citation
}

func (a responseAnnotation) isCitation() bool {
	return a.Type == "url_citation" || a.Type == "file_citation"
}

// responseItemEvent handles both the beginning and the authoritative end of
// an item, including endpoints that send only completed items.
func (s *stream) responseItemEvent(index int, raw json.RawMessage, done bool) error {
	var item struct {
		Type, Name, Arguments, Status, ID, Phase, Role string
		CallID                                         string `json:"call_id"`
		Content                                        []struct {
			Type, Text, Refusal string
			Annotations         []responseAnnotation
		}
		Summary []struct{ Text string }
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	if index < 0 {
		return errors.New("negative Responses output index")
	}
	if done {
		// created_by is output-only provenance. Keep IDs, phase, annotations
		// and opaque reasoning exactly as supplied by the provider.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		delete(fields, "created_by")
		replay, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		s.responses.items[index] = replay
	}
	switch item.Type {
	case "function_call":
		b := s.open(blockKey{toolBlock, index, 0})
		if item.CallID != "" {
			b.id = item.CallID
		}
		if item.Name != "" {
			b.name = item.Name
		}
		if err := s.completeValue(b, item.Arguments); err != nil {
			return err
		}
		if done {
			b.incomplete = item.Status != "" && item.Status != "completed"
			if !b.incomplete && s.reason != llm.StopReasonIncomplete && s.reason != llm.StopReasonLength {
				return s.end(b)
			}
		}
	case "reasoning":
		b := s.open(blockKey{thinkingBlock, index, 0})
		if done {
			var summary string
			for _, part := range item.Summary {
				summary += part.Text
			}
			if err := s.completeValue(b, summary); err != nil {
				return err
			}
			return s.end(b)
		}
	case "message":
		if item.Role != "" && item.Role != "assistant" {
			return fmt.Errorf("unexpected Responses output role %q", item.Role)
		}
		if item.Phase != "" {
			s.responses.phases[index] = item.Phase
		}
		for i, part := range item.Content {
			var text string
			switch part.Type {
			case "output_text":
				text = part.Text
			case "refusal":
				text = part.Refusal
			default:
				continue
			}
			b := s.open(blockKey{textBlock, index, i})
			if err := s.completeValue(b, text); err != nil {
				return err
			}
			if done {
				text := s.message.Content[b.position].(llm.TextContent)
				if part.Annotations != nil {
					text.Citations = nil
					for _, a := range part.Annotations {
						if a.isCitation() {
							text.Citations = append(text.Citations, a.Citation)
						}
					}
					s.message.Content[b.position] = text
				}
				if err := s.end(b); err != nil {
					return err
				}
			}
		}
	case "web_search_call", "file_search_call":
		s.hostedProgress(item.ID, strings.TrimSuffix(item.Type, "_call"), item.Status)
	case "compaction":
		// Opaque, replayable provider state. No local action is required.
	default:
		return fmt.Errorf("unsupported Responses output item %q", item.Type)
	}
	return nil
}

func (s *stream) responsesEvent(data []byte) (bool, error) {
	var e struct {
		Type, Delta, Message, Arguments, Code string
		Index                                 int `json:"output_index"`
		Part                                  int `json:"content_index"`
		Annotation                            responseAnnotation
		Item                                  json.RawMessage
		ItemID                                string `json:"item_id"`
		Response                              struct {
			ID         string
			Error      *apiError
			Incomplete struct{ Reason string } `json:"incomplete_details"`
			Usage      openAIUsage
			Output     []json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return false, err
	}
	if strings.HasPrefix(e.Type, "response.file_search_call.") || strings.HasPrefix(e.Type, "response.web_search_call.") {
		parts := strings.Split(e.Type, ".")
		if len(parts) == 3 {
			s.hostedProgress(e.ItemID, strings.TrimSuffix(parts[1], "_call"), parts[2])
		}
		return false, nil
	}
	switch e.Type {
	case "error":
		return false, &apiError{Message: e.Message, Code: e.Code}
	case "response.cancelled":
		return false, context.Canceled
	case "response.failed":
		if e.Response.Error != nil {
			return false, e.Response.Error
		}
		return false, errors.New("response failed")
	case "response.created":
		s.message.ResponseID = e.Response.ID
	case "response.output_item.added", "response.output_item.done":
		return false, s.responseItemEvent(e.Index, e.Item, e.Type == "response.output_item.done")
	case "response.output_text.annotation.added":
		if e.Annotation.isCitation() {
			b := s.open(blockKey{textBlock, e.Index, e.Part})
			text := s.message.Content[b.position].(llm.TextContent)
			if !slices.Contains(text.Citations, e.Annotation.Citation) {
				text.Citations = append(slices.Clone(text.Citations), e.Annotation.Citation)
				s.message.Content[b.position] = text
			}
		}
	case "response.output_text.delta", "response.refusal.delta":
		return false, s.delta(s.open(blockKey{textBlock, e.Index, e.Part}), e.Delta)
	case "response.reasoning_summary_text.delta":
		return false, s.delta(s.open(blockKey{thinkingBlock, e.Index, 0}), e.Delta)
	case "response.function_call_arguments.done":
		return false, s.completeValue(s.open(blockKey{toolBlock, e.Index, 0}), e.Arguments)
	case "response.function_call_arguments.delta":
		return false, s.delta(s.open(blockKey{toolBlock, e.Index, 0}), e.Delta)
	case "response.completed", "response.incomplete":
		if e.Response.ID != "" {
			s.message.ResponseID = e.Response.ID
		}
		u := e.Response.Usage
		s.message.Usage = llm.Usage{Input: u.Input, Output: u.Output, CacheRead: u.InputDetails.Cached}
		if e.Type == "response.incomplete" {
			s.message.IncompleteReason = e.Response.Incomplete.Reason
			s.reason = llm.StopReasonIncomplete
			if s.message.IncompleteReason == "max_output_tokens" {
				s.reason = llm.StopReasonLength
			}
		}
		for i, raw := range e.Response.Output {
			if err := s.responseItemEvent(i, raw, true); err != nil {
				return false, err
			}
		}
		if e.Type == "response.incomplete" {
			return true, nil
		}
		s.reason = llm.StopReasonStop
		for _, b := range s.ordered {
			if b.key.kind == toolBlock {
				s.reason = llm.StopReasonToolUse
				break
			}
		}
		return true, nil
	}
	return false, nil
}

// finishResponse orders completed items by wire index even when SSE deltas
// arrived interleaved. Some gateways omit the terminal output array; synthesize
// only the missing items from the completed local blocks in that case.
func (s *stream) finishResponse() error {
	r := s.responses
	byIndex := make(map[int][]llm.Content)
	blocks := slices.Clone(s.ordered)
	slices.SortStableFunc(blocks, func(a, b *block) int {
		if a.key.index != b.key.index {
			return cmp.Compare(a.key.index, b.key.index)
		}
		return cmp.Compare(a.key.part, b.key.part)
	})
	content := make([]llm.Content, 0, len(blocks))
	for _, b := range blocks {
		if b.key.kind == toolBlock && s.reason != llm.StopReasonToolUse {
			delete(r.items, b.key.index)
			continue
		}
		part := s.message.Content[b.position]
		if text, ok := part.(llm.TextContent); ok {
			text.Phase = r.phases[b.key.index]
			part = text
		}
		content = append(content, part)
		byIndex[b.key.index] = append(byIndex[b.key.index], part)
	}
	indices := make([]int, 0, len(r.items)+len(byIndex))
	for i := range r.items {
		indices = append(indices, i)
	}
	for i := range byIndex {
		if _, ok := r.items[i]; !ok {
			indices = append(indices, i)
		}
	}
	slices.Sort(indices)
	for _, i := range indices {
		if item, ok := r.items[i]; ok {
			r.replay.Output = append(r.replay.Output, item)
			continue
		}
		items, err := assistantInput(byIndex[i])
		if err != nil {
			return err
		}
		for _, item := range items {
			data, err := json.Marshal(item)
			if err != nil {
				return err
			}
			r.replay.Output = append(r.replay.Output, data)
		}
	}
	s.message.Content = content
	r.replay.ContentHash = contentHash(content)
	r.replay.Stored = r.replay.Stored && (s.reason == llm.StopReasonStop || s.reason == llm.StopReasonToolUse)
	data, err := json.Marshal(r.replay)
	s.message.ProviderState = data
	return err
}
