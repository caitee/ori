package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ori/internal/app"
	"ori/internal/bus"
	"ori/internal/config"
)

func TestAgentSingleReturnsAfterTerminalResponse(t *testing.T) {
	for _, tc := range []struct{ name, delta, reason string }{
		{"empty answer", "{}", "stop"},
		{"truncated tool call", `{"tool_calls":[{"index":0,"id":"one","function":{"name":"read_file","arguments":"{"}}]}`, "length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "data: "+`{"choices":[{"delta":%s,"finish_reason":%q}]}`+"\n\ndata: [DONE]\n\n", tc.delta, tc.reason)
			}))
			defer server.Close()
			cfg := &config.Config{Agents: config.AgentDefaults{Workspace: t.TempDir(), Provider: "local", Model: "test"},
				Providers: config.ProvidersConfig{Connections: map[string]config.Connection{"local": {API: "chat", APIBase: server.URL}}}}
			a, err := app.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer a.Stop()
			old := agentMessageFlag
			agentMessageFlag = "read the file"
			defer func() { agentMessageFlag = old }()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := runAgentSingle(ctx, a, "cli:test", "test"); err != nil {
				t.Fatal(err)
			}
			if ctx.Err() != nil {
				t.Fatal("single-shot CLI timed out waiting for a terminal message")
			}
			sess, err := a.Dispatcher.Session("cli:test")
			if err != nil {
				t.Fatal(err)
			}
			msgs := sess.Messages
			if len(msgs) != 2 || string(msgs[1].StopReason) != tc.reason || len(msgs[1].ToolCalls) != 0 {
				t.Fatalf("unexpected transcript: %+v", msgs)
			}
		})
	}
}

func TestAgentSingleReportsInterruptedRequest(t *testing.T) {
	for _, reason := range []string{"before submission", "cancelled while waiting", "restart while waiting", "closed queue", "aborted reply"} {
		t.Run(reason, func(t *testing.T) {
			b := bus.New(1)
			a := &app.App{Bus: b, Dispatcher: app.NewDispatcher(app.DispatcherOptions{Bus: b})}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if reason == "before submission" {
				cancel()
			}
			done := make(chan error, 1)
			go func() { done <- runAgentSingle(ctx, a, "cli:test", "test") }()
			if reason != "before submission" {
				select {
				case <-b.ConsumeInbound():
				case <-time.After(time.Second):
					t.Fatal("missing input")
				}
				switch reason {
				case "restart while waiting":
					a.Dispatcher.ExecuteCommand(ctx, "/restart", bus.InboundMessage{})
				case "aborted reply":
					b.PublishOutbound(bus.OutboundMessage{SessionKey: "cli:test", ChatID: "test", Metadata: map[string]any{"stop_reason": "aborted", bus.OutboundMetadataAgentEventFinal: true}})
				case "closed queue":
					b.Close()
				default:
					cancel()
				}
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("interrupted request reported success")
				}
				if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
					t.Fatalf("lost cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("one-shot did not exit")
			}
		})
	}
}
