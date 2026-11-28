package message

import (
	"context"
	"testing"

	"ori/internal/bus"
	"ori/internal/tool"
	"ori/internal/tools/tooltest"
)

func TestMessageToolResult(t *testing.T) {
	reg := tool.NewRegistry()
	var sent bus.OutboundMessage
	reg.Register(NewMessageTool(func(_ context.Context, msg bus.OutboundMessage) error { sent = msg; return nil }))
	args := map[string]any{"channel": "cli", "chat_id": "fixture", "content": "hello"}
	result, err := reg.Execute(t.Context(), "message", "call", args, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := tooltest.SingleText(t, result); got != "Message sent to cli:fixture" {
		t.Fatalf("unexpected message result %q", got)
	}
	if sent.Channel != "cli" || sent.ChatID != "fixture" || sent.Content != "hello" {
		t.Fatal(sent)
	}
	delete(args, "chat_id")
	if _, err := reg.Execute(t.Context(), "message", "call", args, nil); err == nil {
		t.Fatal("accepted missing chat_id")
	}
}
