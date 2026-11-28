package message

import (
	"context"
	"fmt"

	"ori/internal/bus"
	"ori/internal/tool"
)

type MessageTool struct {
	tool.Defaults
	send func(context.Context, bus.OutboundMessage) error
}

func NewMessageTool(send func(context.Context, bus.OutboundMessage) error) *MessageTool {
	return &MessageTool{send: send}
}

func (t *MessageTool) Name() string  { return "message" }
func (t *MessageTool) Label() string { return "Send Message" }
func (t *MessageTool) Description() string {
	return "Send a message to a chat channel. Use this when the user asks to send a message to someone or somewhere."
}
func (t *MessageTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"channel": map[string]any{"type": "string", "description": "Channel name (e.g., telegram, discord, wechat)"},
			"chat_id": map[string]any{"type": "string", "description": "Target chat or conversation ID"},
			"content": map[string]any{"type": "string", "description": "Message text to send"},
		},
		"required": []any{"channel", "chat_id", "content"},
		"examples": []any{
			map[string]any{"channel": "telegram", "chat_id": "123456", "content": "Hello!"},
			map[string]any{"channel": "discord", "chat_id": "987654321", "content": "Reminder: standup at 10am"},
		},
	}
}

func (t *MessageTool) Execute(ctx context.Context, _ string, params map[string]any, _ tool.UpdateFn) (*tool.Result, error) {
	channel, _ := params["channel"].(string)
	chatID, _ := params["chat_id"].(string)
	content, _ := params["content"].(string)

	if channel == "" || chatID == "" || content == "" {
		return nil, fmt.Errorf("channel, chat_id, and content are required")
	}

	msg := bus.OutboundMessage{Channel: channel, ChatID: chatID, Content: content, Metadata: map[string]any{bus.OutboundMetadataToolMessage: true}}
	if channel == "cli" {
		if origin, ok := bus.OriginFrom(ctx); ok {
			if origin.Channel != channel || origin.ChatID != chatID {
				return nil, fmt.Errorf("the CLI can only deliver to the current local chat")
			}
			msg.SessionKey = origin.SessionKey
		}
	}
	if err := t.send(ctx, msg); err != nil {
		return nil, err
	}
	return tool.PlainTextResult(fmt.Sprintf("Message sent to %s:%s", channel, chatID)), nil
}
