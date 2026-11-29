package app

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/bus"
	"ori/internal/config"
	"ori/internal/cron"
	"ori/internal/llm"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/tool"
)

type reminderProvider struct {
	scheduleOnFirstTurn bool
	calls               *atomic.Int32
}

func (p reminderProvider) Stream(_ context.Context, _ llm.Model, c llm.Context, _ llm.StreamOptions) llm.EventStream {
	if p.calls != nil {
		p.calls.Add(1)
	}
	answer := llm.AssistantMessage{StopReason: llm.StopReasonStop}
	switch last := c.Messages[len(c.Messages)-1].(type) {
	case llm.UserMessage:
		if p.scheduleOnFirstTurn && len(c.Messages) == 1 {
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
	a.LLMRegistry.Register("test", reminderProvider{scheduleOnFirstTurn: true}, "test")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	a.SetCLIRoute("custom-thread", "chat")
	a.Bus.PublishInbound(bus.InboundMessage{Channel: "cli", ChatID: "chat", SessionKey: "custom-thread", Content: "schedule"})
	for _, want := range []string{"Created job", "due"} {
		select {
		case msg := <-a.Bus.ConsumeOutbound():
			if msg.Receipt != nil {
				msg.Receipt.Receive(func() error { return nil })
			}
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

func TestSharedReminderWaitsForItsCLIConversation(t *testing.T) {
	workspace := t.TempDir()
	newHost := func() *App {
		a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: workspace, Provider: "test", Model: "test"}})
		if err != nil {
			t.Fatal(err)
		}
		a.LLMRegistry.Register("test", reminderProvider{}, "test")
		return a
	}
	host := newHost()
	defer host.Stop()
	owner := newHost()
	defer owner.Stop()
	schedule := cron.CronSchedule{Kind: "at", AtMs: time.Now().Add(100 * time.Millisecond).UnixMilli()}
	for _, key := range []string{"absent", "target"} {
		_, err := owner.CronService.AddJob(t.Context(), key, schedule, cron.CronPayload{Channel: "cli", To: "chat", SessionKey: key, Message: "reminder"}, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	// A foreign process with the same chat ID cannot take either reminder.
	host.SetCLIRoute("foreign", "chat")
	if err := host.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-host.Bus.ConsumeOutbound():
		t.Fatalf("foreign session received %+v", msg)
	case <-time.After(250 * time.Millisecond):
	}
	jobs, err := owner.CronService.ListJobs(true)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("foreign worker consumed a reminder: %v, %v", jobs, err)
	}
	owner.SetCLIRoute("target", "chat")
	if err := owner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-owner.Bus.ConsumeOutbound():
		if msg.Receipt != nil {
			msg.Receipt.Receive(func() error { return nil })
		}
		if msg.SessionKey != "target" || msg.Content != "due" {
			t.Fatalf("wrong target: %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("foreign reminder blocked delivery to its owner")
	}
}

type interruptedReminderProvider struct{ started chan struct{} }

func (p interruptedReminderProvider) Stream(ctx context.Context, _ llm.Model, _ llm.Context, _ llm.StreamOptions) llm.EventStream {
	close(p.started)
	stream := make(chan llm.StreamEvent)
	go func() { <-ctx.Done(); close(stream) }()
	return stream
}

func TestReminderSurvivesShutdownUntilTargetAcceptsReply(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	start := func(provider llm.Provider) *App {
		t.Helper()
		a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: workspace, Provider: "test", Model: "test"}})
		if err != nil {
			t.Fatal(err)
		}
		a.LLMRegistry.Register("test", provider, "test")
		a.SetCLIRoute("cli:one", "one")
		if err := a.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		return a
	}
	provider := interruptedReminderProvider{started: make(chan struct{})}
	first := start(provider)
	job, err := first.CronService.AddJob(t.Context(), "once", cron.CronSchedule{Kind: "at", AtMs: time.Now().Add(75 * time.Millisecond).UnixMilli()}, cron.CronPayload{Channel: "cli", To: "one", Message: "wake up"}, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-provider.started:
	case <-time.After(3 * time.Second):
		t.Fatal("reminder never started")
	}
	first.Stop()
	var calls atomic.Int32
	for _, ack := range []bool{false, true} {
		next := start(reminderProvider{calls: &calls})
		select {
		case msg := <-next.Bus.ConsumeOutbound():
			jobs, err := next.CronService.ListJobs(true)
			if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID || msg.Content != "due" || msg.Receipt == nil {
				t.Fatalf("premature completion: %+v, %v, %v", msg, jobs, err)
			}
			if ack {
				msg.Receipt.Receive(func() error { return nil })
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing recovered reminder")
		}
		if ack {
			deadline := time.Now().Add(time.Second)
			for {
				jobs, err := next.CronService.ListJobs(true)
				if err != nil {
					t.Fatal(err)
				}
				if len(jobs) == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("accepted reminder still scheduled")
				}
				time.Sleep(time.Millisecond)
			}
		}
		next.Stop()
	}
	if calls.Load() != 1 {
		t.Fatalf("generated the recovered reply %d times", calls.Load())
	}
}

func TestReminderBelongsToItsDiscordAccount(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	host := func(token string) *App {
		t.Helper()
		a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: workspace}, Channels: config.ChannelsConfig{Discord: config.DiscordConfig{Token: token}}})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	owner, other := host("MTIz.owner-token.old"), host("NDU2.other-token.old")
	rotated := host("MTIz.owner-token.new")
	defer rotated.Stop()
	ctx := bus.WithOrigin(t.Context(), bus.Origin{Channel: "discord", ChatID: "1", SessionKey: "discord:1"})
	_, err := owner.ToolRegistry.Execute(ctx, "cron", "add", map[string]any{"action": "add", "every_seconds": 60, "message": "private reminder"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := owner.CronService.ListJobs(true)
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	p := jobs[0].Payload
	if p.Account == "" || strings.Contains(p.Account, "owner-token") || !owner.canDeliverReminder(p) || !rotated.canDeliverReminder(p) || other.canDeliverReminder(p) {
		t.Fatalf("wrong account ownership: %+v", p)
	}
	p.Account = ""
	if other.canDeliverReminder(p) {
		t.Fatal("claimed a legacy reminder without an account")
	}
	for _, args := range []map[string]any{{"action": "list"}, {"action": "remove", "job_id": jobs[0].ID}} {
		result, err := other.ToolRegistry.Execute(ctx, "cron", "other", args, nil)
		if err != nil {
			t.Fatal(err)
		}
		if text := result.Content[0].(llm.TextContent).Text; strings.Contains(text, "private reminder") || strings.Contains(text, "Removed") {
			t.Fatal(text)
		}
	}
	owner.Stop()
	other.Stop()
}
