package main

import (
	"context"
	"strings"
	"testing"
	"time"

	appcore "ori/internal/app"
	"ori/internal/bus"
	"ori/internal/runtime"
	"ori/internal/tool/shell"

	tea "charm.land/bubbletea/v2"
)

func TestApprovalPromptAnswersWithKeys(t *testing.T) {
	tests := []struct {
		name string
		key  tea.KeyPressMsg
		want shell.ApprovalDecision
	}{
		{"y allows once", tea.KeyPressMsg{Code: 'y', Text: "y"}, shell.ApprovalOnce},
		{"a allows for session", tea.KeyPressMsg{Code: 'a', Text: "a"}, shell.ApprovalForSession},
		{"n denies", tea.KeyPressMsg{Code: 'n', Text: "n"}, shell.ApprovalDenied},
		{"esc denies", tea.KeyPressMsg{Code: tea.KeyEsc}, shell.ApprovalDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sent := make(chan bus.OutboundMessage, 1)
			approvals := appcore.NewCommandApprovals(func(_ context.Context, msg bus.OutboundMessage) error {
				sent <- msg
				return nil
			}, time.Minute)
			m := newTestModel()
			m.sessionKey = "cli:test"
			m.dispatcher = appcore.NewDispatcher(appcore.DispatcherOptions{Approvals: approvals})
			m.initTranscriptViewport(100, 10)
			m.beginTranscriptPrompt("check the port", time.Now())
			m.reduceRuntimeEvent(runtime.Event{Kind: runtime.EventAgentStart, Timestamp: time.Now()})
			m.reduceRuntimeEvent(runtime.Event{Kind: runtime.EventToolExecutionStart, Timestamp: time.Now(), Data: runtime.ToolStartData{
				ToolCallID: "tool-1", ToolName: "shell", Args: map[string]any{"command": "make build"},
			}})
			m.refreshTranscriptViewport()

			rule, _ := shell.ParseRule("make build")
			result := make(chan shell.ApprovalDecision, 1)
			go func() {
				ctx := bus.WithOrigin(context.Background(), bus.Origin{Channel: "cli", ChatID: "test", SessionKey: "cli:test", SenderID: "user"})
				d, _ := approvals.RequestApproval(ctx, shell.ApprovalRequest{Command: "make build", Reasons: []string{"not allowed"}, Rules: []shell.Rule{rule}})
				result <- d
			}()
			msg := <-sent
			m.Update(approvalRequestMsg{sessionKey: msg.SessionKey, prompt: msg.Metadata[bus.OutboundMetadataApproval].(appcore.ApprovalPrompt)})

			view := plainView(m.View().Content)
			for _, want := range []string{"ori · waiting for approval", "◇ Waiting for approval to run make build", "Allow this command?", "not allowed", `a Allow "make build" for this session`, "n Deny"} {
				if !strings.Contains(view, want) {
					t.Fatalf("view missing %q:\n%s", want, view)
				}
			}
			for _, hidden := range []string{"Type a message", "Esc to stop"} {
				if strings.Contains(view, hidden) {
					t.Fatalf("view should hide %q while approving:\n%s", hidden, view)
				}
			}
			m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
			if len(m.approvals) != 1 || m.textInput.Value() != "" {
				t.Fatal("other keys must not answer the prompt or reach the input")
			}
			m.Update(tt.key)
			if d := <-result; d != tt.want {
				t.Fatalf("decision = %v; want %v", d, tt.want)
			}
			view = plainView(m.View().Content)
			if len(m.approvals) != 0 || strings.Contains(view, "Allow this command?") || strings.Contains(view, "Waiting for approval") {
				t.Fatalf("prompt should close after answering:\n%s", view)
			}
		})
	}
}

func TestAgentEndKeepsApprovalsStillWaiting(t *testing.T) {
	sent := make(chan bus.OutboundMessage, 1)
	approvals := appcore.NewCommandApprovals(func(_ context.Context, msg bus.OutboundMessage) error {
		sent <- msg
		return nil
	}, time.Minute)
	m := newTestModel()
	m.sessionKey = "cli:test"
	m.dispatcher = appcore.NewDispatcher(appcore.DispatcherOptions{Approvals: approvals})
	m.initTranscriptViewport(100, 10)

	ctx, cancel := context.WithCancel(bus.WithOrigin(context.Background(), bus.Origin{Channel: "cli", ChatID: "test", SessionKey: "cli:test"}))
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = approvals.RequestApproval(ctx, shell.ApprovalRequest{Command: "make build", Reasons: []string{"not allowed"}})
	}()
	msg := <-sent
	m.Update(approvalRequestMsg{sessionKey: msg.SessionKey, prompt: msg.Metadata[bus.OutboundMetadataApproval].(appcore.ApprovalPrompt)})

	// A subagent's request outlives the parent turn and must stay answerable.
	m.Update(runtimeEventMsg{ev: runtime.Event{Kind: runtime.EventAgentEnd, SessionID: "other", Timestamp: time.Now()}})
	m.Update(runtimeEventMsg{ev: runtime.Event{Kind: runtime.EventAgentEnd, SessionID: "cli:test", Timestamp: time.Now()}})
	if len(m.approvals) != 1 {
		t.Fatalf("approvals = %d; a request still waiting must stay", len(m.approvals))
	}

	cancel()
	<-done
	m.Update(runtimeEventMsg{ev: runtime.Event{Kind: runtime.EventAgentEnd, SessionID: "cli:test", Timestamp: time.Now()}})
	if len(m.approvals) != 0 {
		t.Fatalf("approvals = %d; a cancelled request must be removed", len(m.approvals))
	}
}

func TestApprovalPromptFoldsLongCommands(t *testing.T) {
	m := newTestModel()
	m.terminalHeight = 40
	lines := make([]string, 50)
	for i := range lines {
		lines[i] = "echo line"
	}
	m.approvals = []pendingApproval{{prompt: appcore.ApprovalPrompt{ID: "1", Command: strings.Join(lines, "\n"), Reasons: []string{"Writes to a file"}}}}
	view := plainView(m.renderApprovalPrompt(80))
	if got := strings.Count(view, "echo line"); got != approvalCommandMaxLines-1 {
		t.Fatalf("shown command lines = %d; want %d:\n%s", got, approvalCommandMaxLines-1, view)
	}
	for _, want := range []string{"... 41 more lines", "Writes to a file", "y Allow once", "n Deny"} {
		if !strings.Contains(view, want) {
			t.Fatalf("prompt missing %q:\n%s", want, view)
		}
	}
}

func TestBackgroundApprovalExpiryRestoresInputWithoutAgentEnd(t *testing.T) {
	sent := make(chan bus.OutboundMessage, 1)
	broker := appcore.NewCommandApprovals(func(_ context.Context, msg bus.OutboundMessage) error { sent <- msg; return nil }, 40*time.Millisecond)
	m := newTestModel()
	m.sessionKey = "cli:test"
	m.dispatcher = appcore.NewDispatcher(appcore.DispatcherOptions{Approvals: broker})
	ctx := bus.WithOrigin(t.Context(), bus.Origin{Channel: "cli", SessionKey: m.sessionKey, ChatID: "test"})
	go broker.RequestApproval(ctx, shell.ApprovalRequest{Command: "make build"})
	msg := <-sent
	prompt := msg.Metadata[bus.OutboundMetadataApproval].(appcore.ApprovalPrompt)
	_, watch := m.Update(approvalRequestMsg{sessionKey: m.sessionKey, prompt: prompt})
	if watch == nil {
		t.Fatal("TUI did not subscribe to approval expiry")
	}
	finished := make(chan tea.Msg, 1)
	go func() { finished <- watch() }()
	select {
	case event := <-finished:
		m.Update(event)
	case <-time.After(time.Second):
		t.Fatal("expiry never reached TUI")
	}
	if len(m.approvals) != 0 || strings.Contains(plainView(m.View().Content), "Allow this command?") {
		t.Fatal("expired approval still captures input")
	}
}
