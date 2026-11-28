package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ori/internal/jsonutil"
	"ori/internal/llm"
)

type blockKind uint8

const (
	textBlock blockKind = iota
	thinkingBlock
	toolBlock
)

// A wire index can refer to several content parts (Responses), or separate
// namespaces for text and tool calls (Chat).
type blockKey struct {
	kind        blockKind
	index, part int
}
type block struct {
	key                          blockKey
	position                     int
	id, name, signature          string
	redacted, closed, incomplete bool
	value                        strings.Builder
}
type stream struct {
	hasCredentials bool
	thinkingOrigin json.RawMessage
	responses      *responseStream
	ctx            context.Context
	out            chan llm.StreamEvent
	message        llm.AssistantMessage
	blocks         map[blockKey]*block
	ordered        []*block
	reason         llm.StopReason
}

func (s *stream) emit(e llm.StreamEvent) {
	m := s.message
	m.Content = slices.Clone(m.Content)
	e.Partial = &m
	terminal := e.Kind == llm.StreamEventDone || e.Kind == llm.StreamEventError
	if terminal {
		e.Message = &m
	}
	select {
	case s.out <- e:
	case <-s.ctx.Done():
		if terminal {
			// A cancelled caller may already have stopped reading. Keep a terminal
			// event for consumers that drain the channel, even under backpressure.
			select {
			case s.out <- e:
				return
			default:
			}
			select {
			case <-s.out:
			default:
			}
			s.out <- e
		}
	}
}

func (s *stream) open(key blockKey) *block {
	if b := s.blocks[key]; b != nil {
		return b
	}
	b := &block{key: key, position: len(s.ordered)}
	s.blocks[key] = b
	s.ordered = append(s.ordered, b)
	var content llm.Content
	var kind llm.StreamEventKind
	switch key.kind {
	case textBlock:
		content = llm.TextContent{}
		kind = llm.StreamEventTextStart
	case thinkingBlock:
		if len(s.thinkingOrigin) != 0 {
			s.message.ProviderState = s.thinkingOrigin
		}
		content = llm.ThinkingContent{}
		kind = llm.StreamEventThinkingStart
	case toolBlock:
		content = llm.ToolCallContent{}
		kind = llm.StreamEventToolCallStart
	}
	s.message.Content = append(s.message.Content, content)
	s.emit(llm.StreamEvent{Kind: kind, ContentIndex: b.position})
	return b
}

func (s *stream) delta(b *block, delta string) error {
	if delta == "" {
		return nil
	}
	if b.closed {
		return errors.New("received delta for completed content block")
	}
	b.value.WriteString(delta)
	kind := llm.StreamEventToolCallDelta
	switch b.key.kind {
	case textBlock:
		text := s.message.Content[b.position].(llm.TextContent)
		text.Text = b.value.String()
		if s.responses != nil {
			text.Phase = s.responses.phases[b.key.index]
		}
		s.message.Content[b.position] = text
		kind = llm.StreamEventTextDelta
	case thinkingBlock:
		s.message.Content[b.position] = llm.ThinkingContent{Thinking: b.value.String()}
		kind = llm.StreamEventThinkingDelta
	case toolBlock:
		s.message.Content[b.position] = llm.ToolCallContent{ID: b.id, Name: b.name}
	}
	s.emit(llm.StreamEvent{Kind: kind, ContentIndex: b.position, Delta: delta})
	return nil
}

func (s *stream) end(b *block) error {
	if b.closed {
		return nil
	}
	e := llm.StreamEvent{ContentIndex: b.position}
	switch b.key.kind {
	case textBlock:
		e.Kind = llm.StreamEventTextEnd
		e.Text = b.value.String()
	case thinkingBlock:
		e.Kind = llm.StreamEventThinkingEnd
		e.Thinking = b.value.String()
		s.message.Content[b.position] = llm.ThinkingContent{Thinking: e.Thinking, Signature: b.signature, Redacted: b.redacted}
	case toolBlock:
		if b.name == "" || b.id == "" {
			return errors.New("tool call missing name or ID")
		}
		var args map[string]any
		if err := jsonutil.Unmarshal([]byte(b.value.String()), &args); err != nil || args == nil {
			return fmt.Errorf("invalid JSON arguments for tool %q", b.name)
		}
		call := llm.ToolCallContent{ID: b.id, Name: b.name, Arguments: args}
		s.message.Content[b.position] = call
		e.Kind = llm.StreamEventToolCallEnd
		e.ToolCall = &call
	}
	b.closed = true
	s.emit(e)
	return nil
}

// Reconcile final items with tokens already delivered, without duplicating
// deltas. Several compatible servers only populate arguments on the done event.
func (s *stream) completeValue(b *block, value string) error {
	if value == "" || value == b.value.String() {
		return nil
	}
	rest, ok := strings.CutPrefix(value, b.value.String())
	if !ok {
		return errors.New("final content differs from streamed deltas")
	}
	return s.delta(b, rest)
}

func (s *stream) finish(err error) {
	if err == nil && s.reason == "" {
		err = errors.New("stream ended without a stop reason")
	}
	toolIDs := map[string]bool{}
	if err == nil {
		for _, b := range s.ordered {
			if b.key.kind == toolBlock {
				if s.reason == llm.StopReasonLength || s.reason == llm.StopReasonIncomplete {
					continue
				}
				if b.incomplete {
					err = fmt.Errorf("incomplete tool call %q in completed response", b.id)
					break
				}
				if toolIDs[b.id] {
					err = fmt.Errorf("duplicate tool call ID %q", b.id)
					break
				}
				toolIDs[b.id] = true
			}
			if err = s.end(b); err != nil {
				break
			}
		}
		if err == nil && s.reason == llm.StopReasonToolUse && len(toolIDs) == 0 {
			err = errors.New("tool stop without a tool call")
		}
	}
	if err == nil && s.responses != nil {
		err = s.finishResponse()
	}
	if s.ctx.Err() != nil {
		err = s.ctx.Err()
	}
	kind := llm.StreamEventDone
	if err != nil {
		kind = llm.StreamEventError
		s.reason = llm.StopReasonError
		if errors.Is(err, context.Canceled) {
			s.reason = llm.StopReasonAborted
		}
		err = classifyProviderError(err, s.message.Provider, s.message.API, s.hasCredentials)
		s.message.ErrorMessage = err.Error()
	}
	if s.reason != llm.StopReasonToolUse {
		// A partial/aborted call has no tool result to replay in the next turn.
		s.message.Content = slices.DeleteFunc(s.message.Content, func(c llm.Content) bool { _, ok := c.(llm.ToolCallContent); return ok })
	}
	s.message.StopReason = s.reason
	s.emit(llm.StreamEvent{Kind: kind, StopReason: s.reason, ErrorMessage: s.message.ErrorMessage, Err: err})
}

func plain(blocks []llm.Content) string {
	var b strings.Builder
	for _, c := range blocks {
		if t, ok := c.(llm.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}
func sameModel(m llm.AssistantMessage, target llm.Model) bool {
	return m.API == target.API && m.Provider == target.Provider && m.Model == target.ID
}
func arguments(c llm.ToolCallContent) (string, error) {
	if c.Arguments == nil {
		return "{}", nil
	}
	b, err := json.Marshal(c.Arguments)
	return string(b), err
}
func imageURL(img llm.ImageContent) string { return "data:" + img.MimeType + ";base64," + img.Data }
func reasoningEnabled(opts llm.StreamOptions) bool {
	return opts.Reasoning != "" && opts.Reasoning != "off"
}
