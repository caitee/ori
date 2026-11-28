package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"ori/internal/llm"
)

// Content holds typed model blocks and owns their transcript encoding.
type Content []llm.Content

// Text creates a single text block.
func Text(s string) Content { return Content{llm.TextContent{Text: s}} }

// Text joins the text blocks used for conversation previews.
func (c Content) Text() string {
	var parts []string
	for _, b := range c {
		if t, ok := b.(llm.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, " ")
}

type diskBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	Phase     string         `json:"phase,omitempty"`
	Signature string         `json:"signature,omitempty"`
	Citations []llm.Citation `json:"citations,omitempty"`
	Data      string         `json:"data,omitempty"`
	MimeType  string         `json:"mime_type,omitempty"`
	Thinking  string         `json:"thinking,omitempty"`
	Redacted  bool           `json:"redacted,omitempty"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// MarshalJSON preserves block boundaries and uses compact strings for ordinary text.
func (c Content) MarshalJSON() ([]byte, error) {
	if len(c) == 1 {
		if b, ok := c[0].(llm.TextContent); ok && b.Signature == "" && b.Phase == "" && len(b.Citations) == 0 {
			return json.Marshal(b.Text)
		}
	}
	blocks := make([]diskBlock, 0, len(c))
	for _, part := range c {
		var b diskBlock
		switch v := part.(type) {
		case llm.TextContent:
			b = diskBlock{Type: "text", Text: v.Text, Phase: v.Phase, Signature: v.Signature, Citations: v.Citations}
		case llm.ImageContent:
			b = diskBlock{Type: "image", Data: v.Data, MimeType: v.MimeType}
		case llm.ThinkingContent:
			b = diskBlock{Type: "thinking", Thinking: v.Thinking, Signature: v.Signature, Redacted: v.Redacted}
		case llm.ToolCallContent:
			b = diskBlock{Type: "tool_call", ID: v.ID, Name: v.Name, Arguments: v.Arguments}
		default:
			return nil, fmt.Errorf("unsupported transcript content %T", part)
		}
		blocks = append(blocks, b)
	}
	return json.Marshal(blocks)
}

// UnmarshalJSON accepts compact text and tagged block arrays used by stored sessions.
func (c *Content) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*c = Text(s)
		return nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(data, &blocks); err != nil {
		return err
	}
	out := make(Content, 0, len(blocks))
	for _, raw := range blocks {
		var b diskBlock
		if len(raw) > 0 && raw[0] == '"' {
			if err := json.Unmarshal(raw, &b.Text); err != nil {
				return err
			}
		} else {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&b); err != nil {
				return err
			}
		}
		var part llm.Content
		switch b.Type {
		case "", "text":
			part = llm.TextContent{Text: b.Text, Phase: b.Phase, Signature: b.Signature, Citations: b.Citations}
		case "image":
			part = llm.ImageContent{Data: b.Data, MimeType: b.MimeType}
		case "thinking":
			part = llm.ThinkingContent{Thinking: b.Thinking, Signature: b.Signature, Redacted: b.Redacted}
		case "tool_call":
			part = llm.ToolCallContent{ID: b.ID, Name: b.Name, Arguments: b.Arguments}
		default:
			continue // Preserve recognized blocks in older or extended transcripts.
		}
		out = append(out, part)
	}
	*c = out
	return nil
}
