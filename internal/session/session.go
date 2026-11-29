package session

import (
	"encoding/json"
	"time"
)

// ToolCall represents a tool call from an assistant message. Arguments are
// preserved so a later turn restored from disk can still see what the model
// asked for, not just that a call happened.
type ToolCall struct {
	Position  *int           `json:"position,omitempty"`
	ID        string         `json:"id"`
	Name      string         `json:"name,omitempty"`
	Arguments map[string]any `json:"arguments"`
}

// Message represents a session message
type Message struct {
	// ReminderOccurrence identifies a completed reply that cron can recover after restart.
	ReminderOccurrence string          `json:"reminder_occurrence,omitempty"`
	CompletedAt        time.Time       `json:"completed_at,omitzero"`
	Timestamp          time.Time       `json:"timestamp,omitzero"`
	ResponseID         string          `json:"response_id,omitempty"`
	ProviderState      json.RawMessage `json:"provider_state,omitempty"`
	IncompleteReason   string          `json:"incomplete_reason,omitempty"`
	API                string          `json:"api,omitempty"`
	Provider           string          `json:"provider,omitempty"`
	Model              string          `json:"model,omitempty"`
	IsError            bool            `json:"is_error,omitempty"`
	Role               string          `json:"role"`
	Content            Content         `json:"content"`
	ToolCalls          []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID         string          `json:"tool_call_id,omitempty"`
	Name               string          `json:"name,omitempty"`
	// StopReason is optional; populated for assistant messages so a session
	// restored from disk can tell normal turns apart from aborted ones.
	StopReason   string `json:"stop_reason,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// Session represents a conversation session
type Session struct {
	Key       string         `json:"key"`
	Messages  []Message      `json:"messages"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	Metadata  map[string]any `json:"metadata"`
}

// SessionInfo represents session metadata for listing
type SessionInfo struct {
	Key                string    `json:"key"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	MessageCount       int       `json:"message_count"`
	LastMessagePreview string    `json:"last_message_preview,omitempty"`
}
