package app

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/bus"
	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/tool"
	"ori/internal/tools/mcp"
	"ori/internal/tools/spawn"
)

type completionBus struct {
	bus.MessageBus
	published chan struct{}
}

func (b *completionBus) SendInbound(ctx context.Context, msg bus.InboundMessage) error {
	err := b.MessageBus.SendInbound(ctx, msg)
	if msg.Background {
		close(b.published)
	}
	return err
}

type spawnTestProvider struct {
	childStarted  chan struct{}
	childDone     chan struct{}
	releaseChild  chan struct{}
	releaseParent chan struct{}
	recursive     bool
}

func (p *spawnTestProvider) Stream(ctx context.Context, _ llm.Model, c llm.Context, _ llm.StreamOptions) llm.EventStream {
	out := make(chan llm.StreamEvent, 1)
	go func() {
		defer close(out)
		msg := llm.AssistantMessage{StopReason: llm.StopReasonStop}
		var text string
		switch {
		case strings.HasPrefix(c.SystemPrompt, "# Subagent"):
			defer close(p.childDone)
			for _, def := range c.Tools {
				if def.Name == "spawn" {
					p.recursive = true
				}
			}
			close(p.childStarted)
			select {
			case <-p.releaseChild:
			case <-ctx.Done():
				return
			}
			text = "child result"
		case len(c.Messages) == 1:
			msg.StopReason = llm.StopReasonToolUse
			msg.Content = []llm.Content{llm.ToolCallContent{ID: "child", Name: "spawn", Arguments: map[string]any{"task": "background work"}}}
		default:
			if _, ok := c.Messages[len(c.Messages)-1].(llm.ToolResultMessage); ok {
				select {
				case <-p.releaseParent:
				case <-ctx.Done():
					return
				}
				text = "parent finished"
			} else {
				text = "summarized result"
			}
		}
		if text != "" {
			msg.Content = []llm.Content{llm.TextContent{Text: text}}
		}
		out <- llm.StreamEvent{Kind: llm.StreamEventDone, Message: &msg, StopReason: msg.StopReason}
	}()
	return out
}

func TestSpawnThroughDispatcher(t *testing.T) {
	for _, mode := range []string{"child finishes first", "parent finishes first", "stop session", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p := &spawnTestProvider{childStarted: make(chan struct{}), childDone: make(chan struct{}), releaseChild: make(chan struct{}), releaseParent: make(chan struct{})}
			a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir(), Provider: "fixture", Model: "fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			observed := &completionBus{a.Bus, make(chan struct{})}
			a.Bus = observed
			a.LLMRegistry.Register("fixture", p, "test")
			if err := a.Start(ctx); err != nil {
				t.Fatal(err)
			}
			stop := sync.OnceFunc(func() { a.Stop() })
			defer stop()
			key := "custom-session"
			if mode == "child finishes first" {
				key = ""
			}
			send := func(input string) {
				a.Bus.PublishInbound(bus.InboundMessage{Channel: "test-channel", ChatID: "chat:123", SenderID: "sender", SessionKey: key, Content: input})
			}
			wait := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			expect := func(text string) {
				t.Helper()
				select {
				case msg := <-a.Bus.ConsumeOutbound():
					if msg.Channel != "test-channel" || msg.ChatID != "chat:123" || msg.ReplyTo != "sender" || msg.Content != text {
						t.Fatalf("outbound: %+v", msg)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			send("start")
			wait(p.childStarted)
			if p.recursive {
				t.Fatal("child received the spawn tool")
			}
			if mode == "child finishes first" {
				close(p.releaseChild)
				wait(observed.published)
			}
			close(p.releaseParent)
			expect("parent finished")
			switch mode {
			case "shutdown":
				stop()
				wait(p.childDone)
				return
			case "stop session":
				if a.Subagents.CancelBySession("another-session") != 0 {
					t.Fatal("cancelled unrelated work")
				}
				send("/stop")
				expect("Stopped active task.")
				wait(p.childDone)
				return
			case "parent finishes first":
				close(p.releaseChild)
			}
			expect("summarized result")
			wantKey := key
			if wantKey == "" {
				wantKey = "test-channel:chat:123"
			}
			sess, err := a.Dispatcher.Session(wantKey)
			if err != nil {
				t.Fatal(err)
			}
			if len(sess.Messages) != 6 || !strings.Contains(sess.Messages[4].Content.Text(), "child result") {
				t.Fatalf("parent transcript: %+v", sess.Messages)
			}
		})
	}
}

func TestSubagentTakesCurrentRegistryForEachTask(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = bus.WithOrigin(ctx, bus.Origin{Channel: "cli", ChatID: "chat", SessionKey: "child-tools"})
	registry := tool.NewRegistry()
	var settings atomic.Pointer[AgentSettings]
	names := make(chan []string, 1)
	settings.Store(&AgentSettings{StreamFn: func(_ context.Context, _ llm.Model, c llm.Context, _ llm.StreamOptions) llm.EventStream {
		var visible []string
		for _, def := range c.Tools {
			visible = append(visible, def.Name)
		}
		names <- visible
		out := make(chan llm.StreamEvent, 1)
		out <- llm.StreamEvent{Kind: llm.StreamEventDone, Message: &llm.AssistantMessage{StopReason: llm.StopReasonStop}}
		close(out)
		return out
	}})
	manager := NewSubagentManager(ctx, &settings, registry, t.TempDir(), bus.New(4))
	defer manager.Stop()
	registry.Register(spawn.NewSpawnTool(manager.Spawn))
	for _, current := range []tool.AgentTool{mcp.NewMCPSearchTool(nil), mcp.NewMCPDescribeTool(nil)} {
		registry.Register(current)
		if _, err := manager.Spawn(ctx, "inspect tools", ""); err != nil {
			t.Fatal(err)
		}
		select {
		case visible := <-names:
			if !slices.Equal(visible, []string{current.Name()}) {
				t.Fatalf("child saw %v, want only %s", visible, current.Name())
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		registry.Unregister(current.Name())
	}
}
