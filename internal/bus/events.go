package bus

import "time"

// InboundMessage represents a message received from a chat channel
type InboundMessage struct {
	// Background marks a completion that should wait for the foreground turn.
	Background bool
	Channel    string
	SenderID   string
	ChatID     string
	Content    string
	Timestamp  time.Time
	Media      []string
	Metadata   map[string]any
	SessionKey string
}

// EffectiveSessionKey uses the channel and chat when no explicit session was selected.
func (m InboundMessage) EffectiveSessionKey() string {
	if m.SessionKey != "" {
		return m.SessionKey
	}
	return m.Channel + ":" + m.ChatID
}

// OutboundMessage represents a message to send to a chat channel
type OutboundMessage struct {
	// Receipt is set for messages that require confirmation from the local conversation.
	Receipt    *DeliveryReceipt `json:"-"`
	SessionKey string
	Channel    string
	ChatID     string
	Content    string
	ReplyTo    string
	Media      []string
	Reasoning  string
	Metadata   map[string]any
}

const (
	// OutboundMetadataPromptTime identifies the submission that started the run.
	OutboundMetadataPromptTime = "prompt_time"
	// OutboundMetadataToolMessage marks an explicit message sent during tool execution.
	OutboundMetadataToolMessage = "tool_message"
	// OutboundMetadataAgentEventFinal marks an outbound response whose final
	// content was already published through the runtime event stream. Rich UIs
	// that subscribe to runtime.Event use this to decide whether they still
	// need to render the outbound message or have already drawn the answer.
	OutboundMetadataAgentEventFinal = "agent_event_final"
	// OutboundMetadataApproval carries a request for the user to approve a tool
	// action. Interactive clients render it instead of the message text.
	OutboundMetadataApproval = "approval"
)
