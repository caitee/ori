package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/bus"
	"ori/internal/config"
	"ori/internal/cron"
	"ori/internal/llm"
)

type reminderStream func(context.Context, llm.Context) llm.EventStream

func (stream reminderStream) Stream(ctx context.Context, _ llm.Model, c llm.Context, _ llm.StreamOptions) llm.EventStream {
	return stream(ctx, c)
}

func newReminderHost(t *testing.T, workspace string, provider llm.Provider) *App {
	t.Helper()
	a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: workspace, Provider: "test", Model: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	a.LLMRegistry.Register("test", provider, "test")
	a.SetCLIRoute("cli:one", "one")
	return a
}

func startReminderHost(t *testing.T, a *App) func() {
	t.Helper()
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() { a.Stop() })
	t.Cleanup(stop)
	return stop
}

func addOneTimeReminder(t *testing.T, a *App) *cron.CronJob {
	t.Helper()
	j, err := a.CronService.AddJob(t.Context(), "once", cron.CronSchedule{Kind: "at", AtMs: time.Now().Add(30 * time.Millisecond).UnixMilli()}, cron.CronPayload{Channel: "cli", To: "one", Message: "scheduled request"}, true)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func receiveReminderEvent[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reminder event")
	}
	var zero T
	return zero
}

func waitForReminderRemoval(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		jobs, err := a.CronService.ListJobs(true)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reminder still stored: %+v", jobs[0].State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReminderDoesNotReplayToolsAfterInterruptedSummary(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "provider error"
		if shutdown {
			name = "restart during summary"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			workspace := t.TempDir()
			var calls atomic.Int32
			summary := make(chan struct{}, 2)
			provider := reminderStream(func(ctx context.Context, c llm.Context) llm.EventStream {
				calls.Add(1)
				events := make(chan llm.StreamEvent, 1)
				if _, ok := c.Messages[len(c.Messages)-1].(llm.ToolResultMessage); ok {
					summary <- struct{}{}
					if shutdown {
						go func() { <-ctx.Done(); close(events) }()
						return events
					}
					events <- llm.StreamEvent{Kind: llm.StreamEventError, Err: errors.New("summary unavailable")}
				} else {
					call := llm.ToolCallContent{ID: "send", Name: "message", Arguments: map[string]any{"channel": "cli", "chat_id": "one", "content": "sent by tool"}}
					events <- llm.StreamEvent{Kind: llm.StreamEventDone, Message: &llm.AssistantMessage{StopReason: llm.StopReasonToolUse, Content: []llm.Content{call}}}
				}
				close(events)
				return events
			})
			a := newReminderHost(t, workspace, provider)
			stop := startReminderHost(t, a)
			addOneTimeReminder(t, a)
			first := receiveReminderEvent(t, a.Bus.ConsumeOutbound())
			if first.Content != "sent by tool" || first.Receipt != nil {
				t.Fatalf("unexpected tool message: %+v", first)
			}
			receiveReminderEvent(t, summary)
			if shutdown {
				stop()
				a = newReminderHost(t, workspace, provider)
				startReminderHost(t, a)
			}
			reply := receiveReminderEvent(t, a.Bus.ConsumeOutbound())
			if reply.Receipt == nil || !strings.Contains(reply.Content, "scheduled request") || !strings.Contains(reply.Content, "did not finish") {
				t.Fatalf("unexpected recovered reply: %+v", reply)
			}
			reply.Receipt.Receive(func() error { return nil })
			waitForReminderRemoval(t, a)
			if calls.Load() != 2 {
				t.Fatalf("made %d model calls, want initial request and summary", calls.Load())
			}
		})
	}
}

func TestStoppingReminderEndsOccurrence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	entered := make(chan struct{}, 4)
	a := newReminderHost(t, t.TempDir(), reminderStream(func(ctx context.Context, _ llm.Context) llm.EventStream {
		entered <- struct{}{}
		stream := make(chan llm.StreamEvent)
		go func() { <-ctx.Done(); close(stream) }()
		return stream
	}))
	startReminderHost(t, a)
	addOneTimeReminder(t, a)
	receiveReminderEvent(t, entered)
	a.Bus.PublishInbound(bus.InboundMessage{Channel: "cli", ChatID: "one", Content: "/stop"})
	if got := receiveReminderEvent(t, a.Bus.ConsumeOutbound()); got.Content != "Stopped active task." {
		t.Fatal(got)
	}
	waitForReminderRemoval(t, a)
	if len(entered) != 0 {
		t.Fatal("stopped task started again")
	}
}

func TestRemovingQueuedReminderPreventsModelCall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	var calls atomic.Int32
	foreground, release := make(chan struct{}), make(chan struct{})
	a := newReminderHost(t, workspace, reminderStream(func(ctx context.Context, c llm.Context) llm.EventStream {
		if calls.Add(1) == 1 {
			close(foreground)
			select {
			case <-ctx.Done():
			case <-release:
			}
		}
		return reminderProvider{}.Stream(ctx, llm.Model{}, c, llm.StreamOptions{})
	}))
	queued, prepared := make(chan struct{}), make(chan struct{})
	path := filepath.Join(workspace, "data", "cron", "jobs.json")
	a.CronService = cron.NewCronService(path, a.canDeliverReminder, func(ctx context.Context, j *cron.CronJob) (string, error) {
		close(queued)
		defer close(prepared)
		return a.prepareReminder(ctx, j)
	}, a.deliverReminder)
	startReminderHost(t, a)
	a.Bus.PublishInbound(bus.InboundMessage{Channel: "cli", ChatID: "one", Content: "foreground"})
	receiveReminderEvent(t, foreground)
	j := addOneTimeReminder(t, a)
	receiveReminderEvent(t, queued)
	other := cron.NewCronService(path, nil, nil, nil)
	removed, err := other.RemoveJob(t.Context(), j.ID, func(cron.CronPayload) bool { return true })
	if err != nil || !removed {
		t.Fatal(removed, err)
	}
	close(release)
	receiveReminderEvent(t, prepared)
	if calls.Load() != 1 {
		t.Fatalf("model called %d times after removal", calls.Load())
	}
	waitForReminderRemoval(t, a)
}

type missingDiscordChat struct{ calls atomic.Int32 }

func (chat *missingDiscordChat) RoundTrip(*http.Request) (*http.Response, error) {
	chat.calls.Add(1)
	return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
}

func TestMissingDiscordChannelDisablesReminder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	remote := new(missingDiscordChat)
	previous := http.DefaultTransport
	http.DefaultTransport = remote
	t.Cleanup(func() { http.DefaultTransport = previous })
	cfg := config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir(), Provider: "test", Model: "test"}, Channels: config.ChannelsConfig{Discord: config.DiscordConfig{Token: "MTIz.example.token"}}}
	a, err := New(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a.LLMRegistry.Register("test", reminderProvider{calls: &calls}, "test")
	startReminderHost(t, a)
	j, err := a.CronService.AddJob(t.Context(), "gone", cron.CronSchedule{Kind: "every", EveryMs: 25}, cron.CronPayload{Channel: "discord", Account: "discord:123", To: "1", Message: "wake up"}, false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		jobs, err := a.CronService.ListJobs(true)
		if err != nil || len(jobs) != 1 || jobs[0].ID != j.ID {
			t.Fatal(jobs, err)
		}
		job := jobs[0]
		if !job.Enabled {
			if job.State.NextRunAtMs != nil || job.State.LastStatus != "failed" || !strings.Contains(job.State.LastError, "404") {
				t.Fatal(job.State)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("permanently rejected reminder remained enabled")
		}
		time.Sleep(5 * time.Millisecond)
	}
	route := bus.WithOrigin(t.Context(), bus.Origin{Channel: "discord", ChatID: "1", SessionKey: "discord:1"})
	list, err := a.ToolRegistry.Execute(route, "cron", "list", map[string]any{"action": "list"}, nil)
	if err != nil || !strings.Contains(list.Content[0].(llm.TextContent).Text, "404") {
		t.Fatal(list, err)
	}
	if calls.Load() != 1 || remote.calls.Load() != 1 {
		t.Fatalf("prepared %d times, sent %d times", calls.Load(), remote.calls.Load())
	}
}

func TestReminderWaitsForForegroundInAnotherHost(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	foregroundHistory := make(chan []llm.Message, 1)
	foreground := newReminderHost(t, workspace, reminderStream(func(ctx context.Context, c llm.Context) llm.EventStream {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-ctx.Done():
			case <-release:
			}
		} else {
			foregroundHistory <- c.Messages
		}
		return reminderProvider{}.Stream(ctx, llm.Model{}, c, llm.StreamOptions{})
	}))
	startReminderHost(t, foreground)
	foreground.Bus.PublishInbound(bus.InboundMessage{Channel: "cli", ChatID: "one", Content: "foreground"})
	receiveReminderEvent(t, entered)

	history := make(chan []llm.Message, 1)
	second := newReminderHost(t, workspace, reminderStream(func(ctx context.Context, c llm.Context) llm.EventStream {
		history <- c.Messages
		return reminderProvider{}.Stream(ctx, llm.Model{}, c, llm.StreamOptions{})
	}))
	// The first host owns the foreground turn; only the second may claim the reminder.
	foreground.SetCLIRoute("", "")
	startReminderHost(t, second)
	addOneTimeReminder(t, second)
	select {
	case <-history:
		t.Fatal("reminder ran during the foreground turn")
	case <-time.After(120 * time.Millisecond):
	}
	close(release)
	if msgs := receiveReminderEvent(t, history); len(msgs) != 3 {
		t.Fatalf("reminder did not see completed foreground history: %+v", msgs)
	}
	reply := receiveReminderEvent(t, second.Bus.ConsumeOutbound())
	reply.Receipt.Receive(func() error { return nil })
	waitForReminderRemoval(t, second)
	// The first host still has an idle agent with the old transcript.
	if _, err := foreground.Dispatcher.ProcessDirect(t.Context(), "follow up", "cli:one", "cli", "one"); err != nil {
		t.Fatal(err)
	}
	if msgs := receiveReminderEvent(t, foregroundHistory); len(msgs) != 5 {
		t.Fatalf("stale idle agent history: %+v", msgs)
	}
}

func TestReminderRetryAfterRestartRecordsOneTurn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspace := t.TempDir()
	first := newReminderHost(t, workspace, reminderStream(func(context.Context, llm.Context) llm.EventStream {
		events := make(chan llm.StreamEvent, 1)
		events <- llm.StreamEvent{Kind: llm.StreamEventError, Err: errors.New("provider unavailable")}
		close(events)
		return events
	}))
	stop := startReminderHost(t, first)
	addOneTimeReminder(t, first)
	deadline := time.Now().Add(3 * time.Second)
	for {
		jobs, err := first.CronService.ListJobs(true)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) == 1 && jobs[0].State.RetryAtMs != 0 {
			if !strings.Contains(jobs[0].State.LastError, "provider unavailable") {
				t.Fatal(jobs[0].State)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing persisted retry")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	restored := newReminderHost(t, workspace, reminderStream(func(ctx context.Context, c llm.Context) llm.EventStream {
		if len(c.Messages) != 1 {
			t.Errorf("retry received %d history messages", len(c.Messages))
		}
		return reminderProvider{}.Stream(ctx, llm.Model{}, c, llm.StreamOptions{})
	}))
	startReminderHost(t, restored)
	reply := receiveReminderEvent(t, restored.Bus.ConsumeOutbound())
	reply.Receipt.Receive(func() error { return nil })
	waitForReminderRemoval(t, restored)
	sess, err := restored.Dispatcher.Session("cli:one")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Messages) != 2 || sess.Messages[0].Role != "user" || sess.Messages[1].Content.Text() != "due" {
		t.Fatalf("unexpected reminder history: %+v", sess.Messages)
	}
}

func TestCompletedReminderTranscriptRecoversReply(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var calls atomic.Int32
	workspace := t.TempDir()
	a := newReminderHost(t, workspace, reminderProvider{calls: &calls})
	stop := startReminderHost(t, a)
	// Drive preparation twice, as if the process stopped before SaveReply.
	job, err := a.CronService.AddJob(t.Context(), "test", cron.CronSchedule{Kind: "every", EveryMs: 60000}, cron.CronPayload{Channel: "cli", To: "one", Message: "remind me"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		if attempt == 1 {
			stop()
			a = newReminderHost(t, workspace, reminderProvider{calls: &calls})
			startReminderHost(t, a)
		}
		text, err := a.prepareReminder(t.Context(), job)
		if err != nil || text != "due" {
			t.Fatal(text, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("model ran %d times", calls.Load())
	}
}
