package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ori/internal/app"
	"ori/internal/config"
)

func TestAgentSingleReturnsAfterTruncatedToolCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"one","function":{"name":"read_file","arguments":"{"}}]},"finish_reason":"length"}]}`+"\n\ndata: [DONE]\n\n")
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
	runAgentSingle(ctx, a, "cli:test", "test")
	if ctx.Err() != nil {
		t.Fatal("single-shot CLI timed out waiting for a terminal message")
	}
	sess, err := a.Dispatcher.Session("cli:test")
	if err != nil {
		t.Fatal(err)
	}
	msgs := sess.Messages
	if len(msgs) != 2 || msgs[1].StopReason != "length" || len(msgs[1].ToolCalls) != 0 {
		t.Fatalf("truncated transcript: %+v", msgs)
	}
}
