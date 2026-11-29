package runtime

import (
	"context"
	stderrors "errors"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	orierrors "ori/internal/errors"
	"ori/internal/llm"
	"ori/internal/tool"
)

// ---------- fakes ----------

// fakeStream scripts a sequence of stream events; each Prompt/Continue drains
// one script in order. If the scripts slice runs out, a terminal error event
// is produced so tests fail loudly rather than hanging.
type fakeStream struct {
	mu      sync.Mutex
	scripts [][]llm.StreamEvent
	calls   int32
}

func (f *fakeStream) add(script ...llm.StreamEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts = append(f.scripts, script)
}

func (f *fakeStream) streamFn() llm.StreamFn {
	return func(ctx context.Context, model llm.Model, c llm.Context, opts llm.StreamOptions) llm.EventStream {
		atomic.AddInt32(&f.calls, 1)
		out := make(chan llm.StreamEvent, 16)
		f.mu.Lock()
		var events []llm.StreamEvent
		if len(f.scripts) > 0 {
			events = f.scripts[0]
			f.scripts = f.scripts[1:]
		}
		f.mu.Unlock()

		go func() {
			defer close(out)
			if events == nil {
				out <- llm.StreamEvent{
					Kind:         llm.StreamEventError,
					StopReason:   llm.StopReasonError,
					ErrorMessage: "fakeStream: no scripted events",
				}
				return
			}
			for _, ev := range events {
				select {
				case <-ctx.Done():
					return
				case out <- ev:
				}
			}
		}()
		return out
	}
}

// fakeTool implements tool.AgentTool. It records every call and produces the
// preset result. If fail != nil the tool returns that error.
type fakeTool struct {
	name       string
	params     map[string]any
	result     *tool.Result
	fail       error
	execMode   tool.ExecutionMode
	onExecute  func(args map[string]any, update tool.UpdateFn)
	calls      int32
	capturedMu sync.Mutex
	captured   []map[string]any
}

func (f *fakeTool) Name() string                      { return f.name }
func (f *fakeTool) Label() string                     { return f.name }
func (f *fakeTool) Description() string               { return "fake tool " + f.name }
func (f *fakeTool) Parameters() map[string]any        { return f.params }
func (f *fakeTool) ExecutionMode() tool.ExecutionMode { return f.execMode }
func (f *fakeTool) PrepareArguments(raw map[string]any) (map[string]any, error) {
	return raw, nil
}

func (f *fakeTool) Execute(
	ctx context.Context, callID string, args map[string]any, update tool.UpdateFn,
) (*tool.Result, error) {
	atomic.AddInt32(&f.calls, 1)
	f.capturedMu.Lock()
	f.captured = append(f.captured, args)
	f.capturedMu.Unlock()
	if f.onExecute != nil {
		f.onExecute(args, update)
	}
	if f.fail != nil {
		return nil, f.fail
	}
	return f.result, nil
}

// helpers ---------------------------------------------------------------

func collectorSink() (func(Event), func() []Event) {
	var mu sync.Mutex
	var events []Event
	return func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		}, func() []Event {
			mu.Lock()
			defer mu.Unlock()
			out := make([]Event, len(events))
			copy(out, events)
			return out
		}
}

func kinds(evs []Event) []EventKind {
	out := make([]EventKind, len(evs))
	for i, e := range evs {
		out[i] = e.Kind
	}
	return out
}

func lastEventOfKind(evs []Event, k EventKind) (Event, bool) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == k {
			return evs[i], true
		}
	}
	return Event{}, false
}

func countKind(evs []Event, k EventKind) int {
	n := 0
	for _, e := range evs {
		if e.Kind == k {
			n++
		}
	}
	return n
}

func assistantDone(text string) []llm.StreamEvent {
	msg := llm.AssistantMessage{
		Content:    []llm.Content{llm.TextContent{Text: text}},
		StopReason: llm.StopReasonStop,
	}
	return []llm.StreamEvent{
		{Kind: llm.StreamEventStart, Partial: &msg},
		{Kind: llm.StreamEventTextDelta, Delta: text, Partial: &msg},
		{Kind: llm.StreamEventDone, StopReason: llm.StopReasonStop, Message: &msg},
	}
}

func assistantToolUse(calls ...llm.ToolCallContent) []llm.StreamEvent {
	content := make([]llm.Content, 0, len(calls))
	for _, c := range calls {
		content = append(content, c)
	}
	msg := llm.AssistantMessage{
		Content:    content,
		StopReason: llm.StopReasonToolUse,
	}
	events := []llm.StreamEvent{
		{Kind: llm.StreamEventStart, Partial: &msg},
	}
	for _, c := range calls {
		cc := c
		events = append(events, llm.StreamEvent{
			Kind:     llm.StreamEventToolCallEnd,
			ToolCall: &cc,
			Partial:  &msg,
		})
	}
	events = append(events, llm.StreamEvent{
		Kind:       llm.StreamEventDone,
		StopReason: llm.StopReasonToolUse,
		Message:    &msg,
	})
	return events
}

func newAgent(t *testing.T, opts Options) *Agent {
	t.Helper()
	a, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// ---------- tests ----------

func TestAgentPromptPlainText(t *testing.T) {
	fs := &fakeStream{}
	fs.add(assistantDone("hello there")...)

	sink, events := collectorSink()

	a := newAgent(t, Options{
		StreamFn: fs.streamFn(),
	})
	a.Subscribe(sink)

	if err := a.Prompt(context.Background(), "ping"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	got := events()
	if countKind(got, EventAgentStart) != 1 {
		t.Fatalf("agent_start count = %d", countKind(got, EventAgentStart))
	}
	if countKind(got, EventAgentEnd) != 1 {
		t.Fatalf("agent_end count = %d; events=%v", countKind(got, EventAgentEnd), kinds(got))
	}
	if countKind(got, EventTurnEnd) != 1 {
		t.Fatalf("turn_end count = %d", countKind(got, EventTurnEnd))
	}

	msgs := a.State().Messages()
	if len(msgs) != 2 {
		t.Fatalf("transcript len = %d; want 2 (user + assistant)", len(msgs))
	}
	if msgs[0].AgentRole() != string(llm.RoleUser) {
		t.Fatalf("msg[0] role = %s", msgs[0].AgentRole())
	}
	if msgs[1].AgentRole() != string(llm.RoleAssistant) {
		t.Fatalf("msg[1] role = %s", msgs[1].AgentRole())
	}
	final, _ := Unwrap(msgs[1])
	assistant, ok := final.(llm.AssistantMessage)
	if !ok || !reflect.DeepEqual(assistant.Content, []llm.Content{llm.TextContent{Text: "hello there"}}) {
		t.Fatalf("final assistant message = %#v", final)
	}
}

func TestIntegrationToolCallRoundtrip(t *testing.T) {
	ft := &fakeTool{
		name:   "echo",
		params: map[string]any{"type": "object"},
		result: &tool.Result{Content: []llm.Content{llm.TextContent{Text: "echoed"}}},
	}

	fs := &fakeStream{}
	call := llm.ToolCallContent{ID: "tc-1", Name: "echo", Arguments: map[string]any{"text": "hello"}}
	fs.add(assistantToolUse(call)...)
	fs.add(assistantDone("done")...)

	sink, events := collectorSink()

	stream := fs.streamFn()
	var requests []llm.Context
	a := newAgent(t, Options{
		StreamFn: func(ctx context.Context, model llm.Model, history llm.Context, opts llm.StreamOptions) llm.EventStream {
			requests = append(requests, history)
			return stream(ctx, model, history, opts)
		},
		Tools: []tool.AgentTool{ft},
	})
	a.Subscribe(sink)

	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	if atomic.LoadInt32(&ft.calls) != 1 {
		t.Fatalf("tool call count = %d", ft.calls)
	}
	if !reflect.DeepEqual(ft.captured, []map[string]any{call.Arguments}) {
		t.Fatalf("tool received arguments %#v", ft.captured)
	}

	got := events()
	if countKind(got, EventToolExecutionStart) != 1 || countKind(got, EventToolExecutionEnd) != 1 {
		t.Fatalf("tool_execution_start/end mismatch: %v", kinds(got))
	}
	if countKind(got, EventTurnEnd) != 2 {
		t.Fatalf("turn_end count = %d; want 2", countKind(got, EventTurnEnd))
	}
	if len(requests) != 2 || len(requests[1].Messages) != 3 {
		t.Fatalf("unexpected model requests: %+v", requests)
	}
	result, ok := requests[1].Messages[2].(llm.ToolResultMessage)
	if !ok || result.ToolCallID != call.ID || result.ToolName != call.Name || result.IsError || !reflect.DeepEqual(result.Content, ft.result.Content) {
		t.Fatalf("second request tool result = %#v", requests[1].Messages[2])
	}
	transcript := a.State().Messages()
	if len(transcript) != 4 {
		t.Fatalf("transcript has %d messages, want 4", len(transcript))
	}
	final, _ := Unwrap(transcript[3])
	assistant, ok := final.(llm.AssistantMessage)
	if !ok || assistant.StopReason != llm.StopReasonStop || !reflect.DeepEqual(assistant.Content, []llm.Content{llm.TextContent{Text: "done"}}) {
		t.Fatalf("final assistant message = %#v", final)
	}
}

func TestAgentParallelTools(t *testing.T) {
	var concurrent int32
	var maxConcurrent int32

	mkTool := func(name string) *fakeTool {
		return &fakeTool{
			name:     name,
			execMode: tool.ExecutionParallel,
			result:   &tool.Result{Content: []llm.Content{llm.TextContent{Text: name + ":ok"}}},
			onExecute: func(args map[string]any, update tool.UpdateFn) {
				c := atomic.AddInt32(&concurrent, 1)
				for {
					m := atomic.LoadInt32(&maxConcurrent)
					if c <= m || atomic.CompareAndSwapInt32(&maxConcurrent, m, c) {
						break
					}
				}
				time.Sleep(30 * time.Millisecond)
				atomic.AddInt32(&concurrent, -1)
			},
		}
	}
	t1 := mkTool("a")
	t2 := mkTool("b")
	t3 := mkTool("c")

	fs := &fakeStream{}
	fs.add(assistantToolUse(
		llm.ToolCallContent{ID: "1", Name: "a", Arguments: map[string]any{}},
		llm.ToolCallContent{ID: "2", Name: "b", Arguments: map[string]any{}},
		llm.ToolCallContent{ID: "3", Name: "c", Arguments: map[string]any{}},
	)...)
	fs.add(assistantDone("done")...)

	a := newAgent(t, Options{
		StreamFn:      fs.streamFn(),
		Tools:         []tool.AgentTool{t1, t2, t3},
		ToolExecution: tool.ExecutionParallel,
	})

	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	if got := atomic.LoadInt32(&maxConcurrent); got < 2 {
		t.Fatalf("expected concurrent execution, maxConcurrent=%d", got)
	}
}

func TestAgentBeforeToolCallBlock(t *testing.T) {
	ft := &fakeTool{name: "danger", result: &tool.Result{}}

	fs := &fakeStream{}
	fs.add(assistantToolUse(llm.ToolCallContent{
		ID: "tc", Name: "danger", Arguments: map[string]any{},
	})...)
	fs.add(assistantDone("done")...)

	a := newAgent(t, Options{
		StreamFn: fs.streamFn(),
		Tools:    []tool.AgentTool{ft},
		BeforeToolCall: func(ctx context.Context, c BeforeToolCallContext) (*BeforeToolCallResult, error) {
			return &BeforeToolCallResult{Block: true, Reason: "nope"}, nil
		},
	})
	sink, events := collectorSink()
	a.Subscribe(sink)

	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if atomic.LoadInt32(&ft.calls) != 0 {
		t.Fatalf("tool must not have executed: calls=%d", ft.calls)
	}

	end, ok := lastEventOfKind(events(), EventToolExecutionEnd)
	if !ok {
		t.Fatalf("missing tool_execution_end")
	}
	td, ok := end.ToolEnd()
	if !ok || !td.IsError {
		t.Fatalf("expected error tool result: %+v", td)
	}
}

func TestAgentAfterToolCallOverride(t *testing.T) {
	ft := &fakeTool{
		name:   "t",
		result: &tool.Result{Content: []llm.Content{llm.TextContent{Text: "original"}}},
	}

	fs := &fakeStream{}
	fs.add(assistantToolUse(llm.ToolCallContent{ID: "1", Name: "t", Arguments: map[string]any{}})...)
	fs.add(assistantDone("done")...)

	a := newAgent(t, Options{
		StreamFn: fs.streamFn(),
		Tools:    []tool.AgentTool{ft},
		AfterToolCall: func(ctx context.Context, c AfterToolCallContext) (*AfterToolCallResult, error) {
			return &AfterToolCallResult{
				Content: []llm.Content{llm.TextContent{Text: "overridden"}},
			}, nil
		},
	})
	sink, events := collectorSink()
	a.Subscribe(sink)

	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	end, _ := lastEventOfKind(events(), EventToolExecutionEnd)
	td, _ := end.ToolEnd()
	content, ok := td.Result.([]llm.Content)
	if !ok || len(content) == 0 {
		t.Fatalf("unexpected result payload: %T", td.Result)
	}
	if text := content[0].(llm.TextContent).Text; text != "overridden" {
		t.Fatalf("afterToolCall override not applied: got %q", text)
	}
}

func TestAgentShouldStopAfterTurn(t *testing.T) {
	ft := &fakeTool{name: "t", result: &tool.Result{Content: []llm.Content{llm.TextContent{Text: "ok"}}}}

	fs := &fakeStream{}
	fs.add(assistantToolUse(llm.ToolCallContent{ID: "1", Name: "t", Arguments: map[string]any{}})...)
	// A second turn would be started if shouldStop returned false. We don't
	// script a second response so the test will fail-fast if that happens.

	stopAfterFirst := int32(0)
	a := newAgent(t, Options{
		StreamFn: fs.streamFn(),
		Tools:    []tool.AgentTool{ft},
		ShouldStopAfter: func(ctx context.Context, c ShouldStopContext) (bool, error) {
			atomic.StoreInt32(&stopAfterFirst, 1)
			return true, nil
		},
	})
	sink, events := collectorSink()
	a.Subscribe(sink)

	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if atomic.LoadInt32(&stopAfterFirst) != 1 {
		t.Fatalf("shouldStopAfter not called")
	}
	if got := countKind(events(), EventTurnEnd); got != 1 {
		t.Fatalf("expected single turn, got %d turn_end events", got)
	}
}

func TestAgentSteeringInjection(t *testing.T) {
	ft := &fakeTool{name: "t", result: &tool.Result{Content: []llm.Content{llm.TextContent{Text: "ok"}}}}

	fs := &fakeStream{}
	fs.add(assistantToolUse(llm.ToolCallContent{ID: "1", Name: "t", Arguments: map[string]any{}})...)
	fs.add(assistantDone("acknowledged")...)

	a := newAgent(t, Options{
		StreamFn: fs.streamFn(),
		Tools:    []tool.AgentTool{ft},
	})

	// Enqueue a steering message before starting; it'll be drained after the
	// first turn's tool batch and fed into the second turn.
	steering := WrapLLM(llm.UserMessage{
		Content:   []llm.Content{llm.TextContent{Text: "steer me"}},
		Timestamp: time.Now(),
	})
	a.Steer(steering)

	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	// After two turns there should be: user + assistant + tool + user(steering) + assistant
	msgs := a.State().Messages()
	if len(msgs) != 5 {
		t.Fatalf("transcript len = %d; want 5: %+v", len(msgs), msgs)
	}
	if msgs[3].AgentRole() != string(llm.RoleUser) {
		t.Fatalf("steering message missing: %s", msgs[3].AgentRole())
	}
}

func TestAgentAbort(t *testing.T) {
	// fakeStream blocks forever until context is cancelled.
	blockStream := func(ctx context.Context, model llm.Model, c llm.Context, opts llm.StreamOptions) llm.EventStream {
		out := make(chan llm.StreamEvent)
		go func() {
			<-ctx.Done()
			close(out)
		}()
		return out
	}
	a := newAgent(t, Options{StreamFn: blockStream})

	done := make(chan error, 1)
	go func() { done <- a.Prompt(context.Background(), "go") }()

	time.Sleep(20 * time.Millisecond)
	a.Abort()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("Abort did not terminate run")
	}

	if msg := a.Snapshot().ErrorMessage; msg == "" {
		t.Fatalf("expected error message after abort")
	}
}

func TestAgentToolNotFound(t *testing.T) {
	fs := &fakeStream{}
	fs.add(assistantToolUse(llm.ToolCallContent{ID: "1", Name: "missing"})...)
	fs.add(assistantDone("done")...)

	a := newAgent(t, Options{StreamFn: fs.streamFn()})
	sink, events := collectorSink()
	a.Subscribe(sink)

	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	end, _ := lastEventOfKind(events(), EventToolExecutionEnd)
	td, _ := end.ToolEnd()
	if !td.IsError {
		t.Fatalf("expected error for missing tool")
	}
}

// ensureToolsVisibleToStreamFn verifies that the tool definitions actually
// reach the StreamFn via llm.Context.Tools.
func TestAgentStreamFnReceivesTools(t *testing.T) {
	received := make(chan []llm.Tool, 1)

	streamFn := func(ctx context.Context, model llm.Model, c llm.Context, opts llm.StreamOptions) llm.EventStream {
		received <- c.Tools
		msg := llm.AssistantMessage{
			Content:    []llm.Content{llm.TextContent{Text: "ok"}},
			StopReason: llm.StopReasonStop,
		}
		out := make(chan llm.StreamEvent, 2)
		out <- llm.StreamEvent{Kind: llm.StreamEventDone, StopReason: llm.StopReasonStop, Message: &msg}
		close(out)
		return out
	}

	ft := &fakeTool{name: "t", params: map[string]any{"type": "object"}}
	a := newAgent(t, Options{StreamFn: streamFn, Tools: []tool.AgentTool{ft}})

	if err := a.Prompt(context.Background(), "ping"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	select {
	case tools := <-received:
		if len(tools) != 1 || tools[0].Name != "t" {
			t.Fatalf("tool defs missing in stream context: %+v", tools)
		}
	case <-time.After(time.Second):
		t.Fatalf("stream function not called")
	}
}

// Sanity check that AgentEnd payload carries new-messages only (not the full
// transcript) — important for channels/memory listeners that persist them.
func TestAgentEndCarriesNewMessages(t *testing.T) {
	fs := &fakeStream{}
	fs.add(assistantDone("hi")...)

	a := newAgent(t, Options{StreamFn: fs.streamFn()})
	sink, events := collectorSink()
	a.Subscribe(sink)

	if err := a.Prompt(context.Background(), "ping"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	end, _ := lastEventOfKind(events(), EventAgentEnd)
	data, ok := end.AgentEnd()
	if !ok {
		t.Fatalf("agent_end data type mismatch")
	}
	// new messages: user + assistant = 2
	if got := len(data.Messages); got != 2 {
		t.Fatalf("AgentEnd.Messages len = %d; want 2", got)
	}
}

func TestSystemPromptOnEveryModelCall(t *testing.T) {
	fs := &fakeStream{}
	fs.add(assistantToolUse(llm.ToolCallContent{ID: "1", Name: "echo"})...)
	fs.add(assistantDone("done")...)
	var prompts []string
	stream := fs.streamFn()
	a := newAgent(t, Options{SystemPrompt: "first", StreamFn: func(ctx context.Context, m llm.Model, c llm.Context, opts llm.StreamOptions) llm.EventStream {
		prompts = append(prompts, c.SystemPrompt)
		return stream(ctx, m, c, opts)
	}})
	a.Subscribe(func(e Event) {
		if e.Kind == EventTurnEnd {
			a.State().SetSystemPrompt("second")
		}
	})
	if err := a.Prompt(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(prompts, []string{"first", "second"}) {
		t.Fatalf("system prompts = %q", prompts)
	}
}

func TestStreamFailurePreservesOneTerminalMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
		events []llm.StreamEvent
	}{
		{name: "closed stream"},
		{name: "provider error", events: []llm.StreamEvent{{Kind: llm.StreamEventError, Partial: &llm.AssistantMessage{}, Message: &llm.AssistantMessage{StopReason: llm.StopReasonError, ErrorMessage: "provider failed"}}}},
		{name: "abort", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			partial := llm.AssistantMessage{Content: []llm.Content{llm.TextContent{Text: "partial"}}}
			stream := func(context.Context, llm.Model, llm.Context, llm.StreamOptions) llm.EventStream {
				ch := make(chan llm.StreamEvent, 2)
				ch <- llm.StreamEvent{Kind: llm.StreamEventTextDelta, Partial: &partial}
				for _, ev := range tc.events {
					ch <- ev
				}
				if !tc.cancel {
					close(ch)
				}
				return ch
			}
			a := newAgent(t, Options{StreamFn: stream})
			var end []AgentMessage
			a.Subscribe(func(e Event) {
				if tc.cancel && e.Kind == EventMessageUpdate {
					a.Abort()
				}
				if data, ok := e.AgentEnd(); ok {
					end = data.Messages
				}
			})
			err := a.Prompt(context.Background(), "go")
			if err == nil || a.Snapshot().ErrorMessage == "" {
				t.Fatalf("missing failure: %v", err)
			}
			if len(end) != 2 || !reflect.DeepEqual(end, a.State().Messages()) {
				t.Fatalf("event and state disagree: %v / %v", end, a.State().Messages())
			}
			m, _ := Unwrap(end[1])
			got := m.(llm.AssistantMessage)
			want := llm.StopReasonError
			if tc.cancel {
				want = llm.StopReasonAborted
			}
			if got.StopReason != want || got.ErrorMessage == "" || !reflect.DeepEqual(got.Content, partial.Content) {
				t.Fatalf("terminal message: %+v", got)
			}
		})
	}
}

func TestToolSchemaBeforeHookAndExecution(t *testing.T) {
	ft := &fakeTool{name: "count", params: map[string]any{"type": "object", "properties": map[string]any{"count": map[string]any{"type": "integer"}}, "required": []any{"count"}}}
	fs := &fakeStream{}
	fs.add(assistantToolUse(llm.ToolCallContent{ID: "bad", Name: "count"}, llm.ToolCallContent{ID: "good", Name: "count", Arguments: map[string]any{"count": "7"}})...)
	fs.add(assistantDone("done")...)
	var hooks []string
	a := newAgent(t, Options{StreamFn: fs.streamFn(), Tools: []tool.AgentTool{ft}, BeforeToolCall: func(ctx context.Context, c BeforeToolCallContext) (*BeforeToolCallResult, error) {
		hooks = append(hooks, c.ToolCall.ID)
		if c.Args["count"] != 7 {
			t.Errorf("hook args = %v", c.Args)
		}
		return nil, nil
	}})
	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hooks, []string{"good"}) || ft.calls != 1 || ft.captured[0]["count"] != 7 {
		t.Fatalf("hooks=%v executions=%v", hooks, ft.captured)
	}
	msg, _ := Unwrap(a.State().Messages()[2])
	if r := msg.(llm.ToolResultMessage); !r.IsError || r.ToolCallID != "bad" {
		t.Fatalf("invalid call result = %+v", r)
	}
}

func TestSteeringPrecedesFollowUpAfterText(t *testing.T) {
	fs := &fakeStream{}
	for _, s := range []string{"first", "second", "third"} {
		fs.add(assistantDone(s)...)
	}
	a := newAgent(t, Options{StreamFn: fs.streamFn()})
	a.FollowUp(WrapLLM(llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: "follow-up"}}}))
	var once sync.Once
	a.Subscribe(func(e Event) {
		if e.Kind == EventMessageUpdate {
			once.Do(func() { a.Steer(WrapLLM(llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: "steer"}}})) })
		}
	})
	if err := a.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	msgs := a.State().Messages()
	if len(msgs) != 6 || a.HasQueued() {
		t.Fatalf("messages=%v queued=%t", msgs, a.HasQueued())
	}
	for i, want := range []string{"go", "steer", "follow-up"} {
		m, _ := Unwrap(msgs[2*i])
		if got := m.(llm.UserMessage).Content[0].(llm.TextContent).Text; got != want {
			t.Fatalf("user message %d = %q", i, got)
		}
	}
}

func TestMaxToolIterationsCountsBatches(t *testing.T) {
	for _, tc := range []struct {
		name      string
		limit     int
		terminate bool
		wantLimit bool
		wantCalls int32
	}{
		{"limited", 1, false, true, 1},
		{"explicit stop at limit", 1, true, false, 1},
		{"unlimited", 0, false, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStream{}
			fs.add(assistantToolUse(llm.ToolCallContent{ID: "a", Name: "t"}, llm.ToolCallContent{ID: "b", Name: "t"})...)
			fs.add(assistantDone("done")...)
			ft := &fakeTool{name: "t", result: &tool.Result{Terminate: tc.terminate}}
			a := newAgent(t, Options{StreamFn: fs.streamFn(), Tools: []tool.AgentTool{ft}, MaxToolIterations: tc.limit})
			if tc.wantLimit {
				a.FollowUp(WrapLLM(llm.UserMessage{}))
			}
			err := a.Prompt(context.Background(), "test")
			if tc.wantLimit {
				var limitErr *orierrors.Error
				if !stderrors.As(err, &limitErr) || limitErr.Code != orierrors.CodeRuntimeToolIterationLimit || !a.HasQueued() {
					t.Fatalf("limit error=%v, queued=%t", err, a.HasQueued())
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if ft.calls != 2 || fs.calls != tc.wantCalls {
				t.Fatalf("tool calls=%d model calls=%d", ft.calls, fs.calls)
			}
		})
	}
}

func TestAgentMixedToolExecutionModes(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		agentMode, parallelMode, serialMode tool.ExecutionMode
	}{
		{"parallel agent", tool.ExecutionParallel, tool.ExecutionDefault, tool.ExecutionSequential},
		{"sequential agent", tool.ExecutionSequential, tool.ExecutionParallel, tool.ExecutionDefault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			started := make(chan string, 4)
			release := make(map[string]chan struct{})
			var calls []llm.ToolCallContent
			var tools []tool.AgentTool
			names := []string{"first", "second", "serial", "last"}
			for _, name := range names {
				mode := tc.parallelMode
				if name == "serial" {
					mode = tc.serialMode
				}
				gate := make(chan struct{})
				release[name] = gate
				tools = append(tools, &fakeTool{name: name, execMode: mode, onExecute: func(map[string]any, tool.UpdateFn) {
					started <- name
					select {
					case <-gate:
					case <-ctx.Done():
					}
				}})
				calls = append(calls, llm.ToolCallContent{Name: name, ID: name})
			}
			stream := &fakeStream{}
			stream.add(assistantToolUse(calls...)...)
			stream.add(assistantDone("done")...)
			agent := newAgent(t, Options{Tools: tools, StreamFn: stream.streamFn(), ToolExecution: tc.agentMode})
			done := make(chan error, 1)
			go func() { done <- agent.Prompt(ctx, "run tools") }()
			next := func() string {
				t.Helper()
				select {
				case name := <-started:
					return name
				case <-ctx.Done():
					t.Fatal("timed out waiting for tool to start")
					return ""
				}
			}
			pair := []string{next(), next()}
			slices.Sort(pair)
			if !slices.Equal(pair, names[:2]) {
				t.Fatalf("first tools started = %v", pair)
			}
			close(release["second"])
			assertBlocked := func() {
				t.Helper()
				select {
				case name := <-started:
					t.Fatalf("%s started before the preceding group finished", name)
				case <-time.After(20 * time.Millisecond):
				}
			}
			assertBlocked()
			close(release["first"])
			if name := next(); name != "serial" {
				t.Fatalf("started %s before serial tool", name)
			}
			assertBlocked()
			close(release["serial"])
			if name := next(); name != "last" {
				t.Fatalf("last tool = %s", name)
			}
			close(release["last"])
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var results []string
			for _, message := range agent.State().Messages() {
				raw, _ := Unwrap(message)
				if result, ok := raw.(llm.ToolResultMessage); ok {
					results = append(results, result.ToolCallID)
				}
			}
			if !slices.Equal(results, names) {
				t.Fatalf("tool result order = %v, want %v", results, names)
			}
		})
	}
}

func TestAgentListenerOrderAndSubscriptionChanges(t *testing.T) {
	stream := &fakeStream{}
	stream.add(assistantDone("done")...)
	agent := newAgent(t, Options{StreamFn: stream.streamFn()})
	var calls []string
	var unsubscribe func()
	agent.Subscribe(func(event Event) {
		calls = append(calls, "first")
		if event.Kind == EventAgentStart {
			unsubscribe()
			unsubscribe()
			agent.Subscribe(func(Event) { calls = append(calls, "late") })
		}
	})
	unsubscribe = agent.Subscribe(func(Event) { calls = append(calls, "removed") })
	agent.Subscribe(func(Event) { calls = append(calls, "third") })
	if err := agent.Prompt(t.Context(), "run"); err != nil {
		t.Fatal(err)
	}
	if len(calls) < 6 || len(calls)%3 != 0 {
		t.Fatalf("unexpected notifications: %v", calls)
	}
	for offset := 0; offset < len(calls); offset += 3 {
		want := []string{"first", "third", "late"}
		if offset == 0 {
			want = []string{"first", "removed", "third"}
		}
		if got := calls[offset : offset+3]; !slices.Equal(got, want) {
			t.Fatalf("event %d listeners = %v, want %v", offset/3, got, want)
		}
	}
}
