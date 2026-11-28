package runtime

import (
	"context"
	"reflect"
	"strings"
	"testing"

	orierrors "ori/internal/errors"
	"ori/internal/llm"
	"ori/internal/tool"
)

func TestWindowTrimsOutgoingHistoryOnEveryToolRound(t *testing.T) {
	text := func(value string) []llm.Content { return []llm.Content{llm.TextContent{Text: value}} }
	older := WrapLLM(llm.UserMessage{Content: text(strings.Repeat("old ", 300))})
	recent := WrapLLM(llm.UserMessage{Content: text("recent question")})
	reply := WrapLLM(llm.AssistantMessage{Content: text(strings.Repeat("prior answer ", 40))})
	initial := []AgentMessage{older, WrapLLM(llm.AssistantMessage{Content: text("old answer")}), recent, reply}
	giver := &fakeTool{name: "lookup", result: &tool.Result{Content: text(strings.Repeat("result ", 60))}}
	call := llm.ToolCallContent{ID: "one", Name: "lookup"}
	f := &fakeStream{}
	f.add(assistantToolUse(call)...)
	f.add(assistantDone("finished")...)
	var requests [][]llm.Message
	a := newAgent(t, Options{Model: llm.Model{ContextWindow: 335}, MaxTokens: 30, SystemPrompt: "instructions", InitialHistory: initial, Tools: []tool.AgentTool{giver},
		StreamFn: func(ctx context.Context, m llm.Model, c llm.Context, o llm.StreamOptions) llm.EventStream {
			requests = append(requests, c.Messages)
			return f.streamFn()(ctx, m, c, o)
		}})
	if err := a.Prompt(t.Context(), "now"); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || len(requests[0]) != 3 || len(requests[1]) != 3 {
		t.Fatalf("unexpected requests: %+v", requests)
	}
	r, _ := Unwrap(recent)
	if !reflect.DeepEqual(requests[0][0], r) || !reflect.DeepEqual(requests[0][2], requests[1][0]) {
		t.Fatal("lost recent user input")
	}
	ac := requests[1][1].(llm.AssistantMessage).Content[0].(llm.ToolCallContent)
	tr := requests[1][2].(llm.ToolResultMessage)
	if ac.ID != call.ID || tr.ToolCallID != ac.ID || tr.IsError {
		t.Fatalf("tool batch split: %+v %+v", ac, tr)
	}
	if history := a.State().Messages(); !reflect.DeepEqual(initial, history[:len(initial)]) || len(history) != 8 {
		t.Fatalf("full transcript was trimmed: %+v", history)
	}
}

func TestWindowKeepsLatestUserAndWholeParallelToolBatch(t *testing.T) {
	result := func(id, data string) llm.Message {
		return llm.ToolResultMessage{ToolCallID: id, Content: []llm.Content{llm.TextContent{Text: data}}, Details: make(chan int)}
	}
	user := llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: "current task"}}}
	calls := llm.AssistantMessage{Content: []llm.Content{llm.ToolCallContent{ID: "a", Name: "read"}, llm.ToolCallContent{ID: "b", Name: "read"}}}
	last := []llm.Message{calls, result("a", "A"), result("b", "B")}
	older := llm.AssistantMessage{Content: []llm.Content{llm.ToolCallContent{ID: "old", Name: "read"}}}
	c := llm.Context{Messages: append([]llm.Message{user, older, result("old", strings.Repeat("x", 2048))}, last...)}
	if err := fitContextWindow(&c, 200, 20); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Messages, append([]llm.Message{user}, last...)) {
		t.Fatalf("unexpected retained batch: %+v", c.Messages)
	}
}

func TestContextWindowOverflowStopsBeforeProvider(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, system string
		tools                []tool.AgentTool
		output               int
	}{
		{"user", strings.Repeat("prompt", 100), "", nil, 10},
		{"system", "hi", strings.Repeat("guidelines", 100), nil, 10},
		{"tool schema", "hi", "", []tool.AgentTool{&fakeTool{name: "test", params: map[string]any{"description": strings.Repeat("schema", 100)}}}, 10},
		{"output reservation", "hi", "", nil, 99},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeStream{}
			a := newAgent(t, Options{Model: llm.Model{ContextWindow: 100}, MaxTokens: tc.output, SystemPrompt: tc.system, Tools: tc.tools, StreamFn: f.streamFn()})
			if err := a.Prompt(t.Context(), tc.prompt); !orierrors.IsContextOverflow(err) || f.calls != 0 {
				t.Fatalf("provider calls=%d err=%v", f.calls, err)
			}
		})
	}
}

func TestOversizedCurrentBatchIsNeverSplit(t *testing.T) {
	batch := []llm.Message{
		llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: "current task"}}},
		llm.AssistantMessage{Content: []llm.Content{llm.ToolCallContent{ID: "a"}, llm.ToolCallContent{ID: "b"}}},
		llm.ToolResultMessage{ToolCallID: "a", Content: []llm.Content{llm.TextContent{Text: strings.Repeat("x", 4096)}}},
		llm.ToolResultMessage{ToolCallID: "b"},
	}
	c := llm.Context{Messages: batch}
	if err := fitContextWindow(&c, 200, 20); !orierrors.IsContextOverflow(err) || !reflect.DeepEqual(c.Messages, batch) {
		t.Fatalf("oversized current batch: messages=%+v, error=%v", c.Messages, err)
	}
}
