package app

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/bus"
	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/tool"
)

type reminderProvider struct{}

func (reminderProvider) Stream(_ context.Context, _ llm.Model, c llm.Context, _ llm.StreamOptions) llm.EventStream {
	answer := llm.AssistantMessage{StopReason: llm.StopReasonStop}
	switch last := c.Messages[len(c.Messages)-1].(type) {
	case llm.UserMessage:
		if len(c.Messages) == 1 {
			answer.StopReason = llm.StopReasonToolUse
			answer.Content = []llm.Content{llm.ToolCallContent{ID: "job", Name: "cron", Arguments: map[string]any{"action": "add", "at": time.Now().Add(150 * time.Millisecond).Format(time.RFC3339Nano), "message": "reminder text"}}}
		} else {
			answer.Content = []llm.Content{llm.TextContent{Text: "due"}}
		}
	case llm.ToolResultMessage:
		answer.Content = last.Content
	}
	out := make(chan llm.StreamEvent, 1)
	out <- llm.StreamEvent{Kind: llm.StreamEventDone, Message: &answer}
	close(out)
	return out
}

func TestReminderReturnsToOriginalSession(t *testing.T) {
	a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir(), Provider: "test", Model: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	a.LLMRegistry.Register("test", reminderProvider{}, "test")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	a.Bus.PublishInbound(bus.InboundMessage{Channel: "cli", ChatID: "chat", SessionKey: "custom-thread", Content: "schedule"})
	for _, want := range []string{"Created job", "due"} {
		select {
		case msg := <-a.Bus.ConsumeOutbound():
			if msg.ChatID != "chat" || !strings.Contains(msg.Content, want) {
				t.Fatalf("reply %+v, want %q", msg, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	sess, err := a.SessionStore.GetOrCreate("custom-thread")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Messages) != 6 || sess.Messages[4].Content.Text() != "reminder text" {
		t.Fatalf("incomplete reminder lifecycle: %+v", sess.Messages)
	}
}

func TestMessageToolRoutesDeliveryAndReportsFailure(t *testing.T) {
	a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	args := map[string]any{"channel": "cli", "chat_id": "destination", "content": "body"}
	if _, err = a.ToolRegistry.Execute(t.Context(), "message", "call", args, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-a.Bus.ConsumeOutbound():
		if msg.ChatID != "destination" || msg.Content != "body" {
			t.Fatal(msg)
		}
	default:
		t.Fatal("send acknowledged without a queued message")
	}
	args["channel"] = "missing"
	if res, err := a.ToolRegistry.Execute(t.Context(), "message", "call", args, nil); err == nil || res != nil {
		t.Fatalf("acknowledged unavailable destination: %v %v", res, err)
	}
}

// Block AgentEnd to exercise the interval after the runtime's last steering check.
func TestSteeringAtAgentEndAndSessionReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	b := bus.New(12)
	store, err := session.NewFileSessionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stream := func(_ context.Context, _ llm.Model, c llm.Context, _ llm.StreamOptions) llm.EventStream {
		last := c.Messages[len(c.Messages)-1].(llm.UserMessage).Content[0].(llm.TextContent)
		ch := make(chan llm.StreamEvent, 1)
		ch <- llm.StreamEvent{Kind: llm.StreamEventDone, Message: &llm.AssistantMessage{StopReason: llm.StopReasonStop, Content: []llm.Content{last}}}
		close(ch)
		return ch
	}
	d := NewDispatcher(DispatcherOptions{
		Bus:          b,
		SessionStore: store,
		ToolRegistry: tool.NewRegistry(),
		Settings: AgentSettings{
			StreamFn: stream,
		},
	})
	atEnd, release := make(chan struct{}), make(chan struct{})
	once := sync.Once{}
	d.SubscribeRuntimeEvents(func(e runtime.Event) {
		if e.Kind == runtime.EventAgentEnd {
			once.Do(func() {
				close(atEnd)
				select {
				case <-release:
				case <-ctx.Done():
				}
			})
		}
	})
	send := func(text string) {
		d.handleInbound(ctx, bus.InboundMessage{SessionKey: "s", Channel: "cli", ChatID: "s", Content: text})
	}
	send("first")
	select {
	case <-atEnd:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	send("second")
	close(release)
	select {
	case msg := <-b.ConsumeOutbound():
		if msg.Content != "second" {
			t.Fatal(msg.Content)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	d.inboundWorkers.Wait()
	before := d.agents["s"].agent
	out, err := d.ProcessDirect(ctx, "third", "s", "cli", "s")
	if err != nil || out.Content != "third" || before == nil || before != d.agents["s"].agent {
		t.Fatal("expected the same resident agent", err)
	}
	sess, err := store.GetOrCreate("s")
	if err != nil || len(sess.Messages) != 6 || sess.Messages[2].Content.Text() != "second" {
		t.Fatalf("history %+v, %v", sess, err)
	}
}

func TestIdleAgentExpiresAndRebuildsFromSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := session.NewFileSessionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	stream := func(ctx context.Context, _ llm.Model, c llm.Context, _ llm.StreamOptions) llm.EventStream {
		last := c.Messages[len(c.Messages)-1].(llm.UserMessage).Content[0].(llm.TextContent).Text
		if last == "hold" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		if last == "resume" && (len(c.Messages) != 3 || c.Messages[0].(llm.UserMessage).Content[0].(llm.TextContent).Text != "first") {
			t.Errorf("rebuilt context: %+v", c.Messages)
		}
		out := make(chan llm.StreamEvent, 1)
		out <- llm.StreamEvent{Kind: llm.StreamEventDone, Message: &llm.AssistantMessage{StopReason: llm.StopReasonStop, Content: session.Text(last)}}
		close(out)
		return out
	}
	d := NewDispatcher(DispatcherOptions{SessionStore: store, ToolRegistry: tool.NewRegistry(), Settings: AgentSettings{StreamFn: stream}})
	d.agentIdleTimeout = 20 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, err := d.ProcessDirect(ctx, "hold", "active", "cli", "active")
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := d.ProcessDirect(ctx, "first", "idle", "cli", "idle"); err != nil {
		t.Fatal(err)
	}
	for {
		d.mu.Lock()
		_, cached := d.agents["idle"]
		d.mu.Unlock()
		if !cached {
			break
		}
		select {
		case <-time.After(time.Millisecond):
		case <-ctx.Done():
			t.Fatal("idle agent was retained")
		}
	}
	if d.ActiveCount() != 1 {
		t.Fatal("idle expiration lost the active run")
	}
	if out, err := d.ProcessDirect(ctx, "resume", "idle", "cli", "idle"); err != nil || out == nil || out.Content != "resume" {
		t.Fatalf("resumed reply: %+v, %v", out, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
