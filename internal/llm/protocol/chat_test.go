package protocol

import (
	"reflect"
	"testing"

	"ori/internal/llm"
)

func TestChatAttachesToolImagesAfterAllReplies(t *testing.T) {
	img := llm.ImageContent{MimeType: "image/png", Data: "AQID"}
	c := llm.Context{Messages: []llm.Message{
		llm.AssistantMessage{Content: []llm.Content{llm.ToolCallContent{ID: "a", Name: "read_file"}, llm.ToolCallContent{ID: "b", Name: "read_file"}}},
		llm.ToolResultMessage{ToolCallID: "a", Content: []llm.Content{llm.TextContent{Text: "file caption"}, img}},
		llm.ToolResultMessage{ToolCallID: "b", Content: []llm.Content{llm.TextContent{Text: "second file"}}},
		llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: "next turn"}}},
	}}
	body, err := chatRequest(llm.Model{}, c, llm.StreamOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	messages := body["messages"].([]object)
	want := []object{
		{"role": "tool", "tool_call_id": "a", "content": "file caption"},
		{"role": "tool", "tool_call_id": "b", "content": "second file"},
		{"role": "user", "content": []object{{"type": "text", "text": `Image from tool call "a":`}, {"type": "image_url", "image_url": object{"url": "data:image/png;base64,AQID"}}}},
		{"role": "user", "content": "next turn"},
	}
	if len(messages) == 0 || !reflect.DeepEqual(messages[1:], want) {
		t.Fatalf("unexpected messages %+v", messages)
	}
}
