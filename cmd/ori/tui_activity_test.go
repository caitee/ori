package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"ori/internal/app"
	"ori/internal/bus"
	"ori/internal/llm"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/tool"

	tea "charm.land/bubbletea/v2"
)

func TestTurnTimingPlacement(t *testing.T) {
	start := time.Date(2026, 11, 28, 14, 35, 0, 0, time.Local)
	for _, tc := range []struct {
		duration        time.Duration
		reason          llm.StopReason
		history, footer string
	}{
		{8 * time.Second, llm.StopReasonStop, "", "Done · 8s"},
		{time.Minute, llm.StopReasonStop, "", "Done · 1m0s"},
		{time.Minute + time.Millisecond, llm.StopReasonStop, "Worked for 1m0s · 14:36", ""},
		{83 * time.Second, llm.StopReasonStop, "Worked for 1m23s · 14:36", ""},
		{8 * time.Second, llm.StopReasonError, "Failed after 8s · 14:35", ""},
		{8 * time.Second, llm.StopReasonAborted, "Stopped after 8s · 14:35", ""},
	} {
		m := newTestModel()
		m.beginTranscriptPrompt("question", start)
		reply := runtime.WrapLLM(llm.AssistantMessage{StopReason: tc.reason, Content: session.Text("reply")})
		m.Update(runtimeEventMsg{runtime.Event{
			Kind: runtime.EventAgentEnd, Timestamp: start.Add(tc.duration),
			Data: runtime.AgentEndData{Messages: []runtime.AgentMessage{reply}},
		}})
		history := plainView(m.transcriptViewportText)
		if tc.history != "" {
			assertInOrder(t, history, "reply", tc.history)
		} else if strings.Contains(history, "Worked for") {
			t.Fatal(history)
		}
		if got := plainView(m.statusLine(m.transcript.activeAssistant(), 0, 80)); got != tc.footer {
			t.Fatalf("footer %q want %q", got, tc.footer)
		}
		m.beginPromptForTranscript("again", start.Add(2*time.Minute))
		if strings.Contains(plainView(m.View().Content), "Done ·") {
			t.Fatal("previous completion leaked into new turn")
		}
	}
}

func TestActivityGroupsRespectTranscriptBoundaries(t *testing.T) {
	var tr transcript
	ts := time.Now()
	a := tr.appendAssistantBlock("a", ts)
	call := func(id, name string, args map[string]any, err bool, output string) {
		a.upsertToolStart(id, name, args, ts)
		a.finishTool(id, name, output, err, ts.Add(time.Second))
	}
	call("1", "read_file", map[string]any{"path": "src/a.go"}, false, "package main")
	call("2", "read_file", map[string]any{"path": "src/b.go"}, false, "package main")
	call("3", "read_file", map[string]any{"path": "missing.go"}, true, "permission denied")
	a.appendTextDelta("comment", ts)
	call("4", "grep", map[string]any{"pattern": "needle", "path": "src"}, false, "match")
	call("5", "grep", map[string]any{"pattern": "second", "path": "src"}, false, "match")
	call("6", "write_file", map[string]any{"path": "notes"}, false, "ok")
	call("7", "shell", map[string]any{"command": "go test"}, true, "starting tests\n\n[Command exited with code 1]")
	ctx := renderContext{width: 80}
	out := plainView(transcriptRenderer{}.renderTranscript(tr, ctx))
	assertInOrder(t, out, "Read a.go, b.go · 2 reads", "Read missing.go", "permission denied", "comment", "needle in src, second in src · 2 searches", "Wrote notes", "Run go test", "Command exited with code 1")
	if strings.Contains(out, "package main") || strings.Contains(out, "starting tests") {
		t.Fatal(out)
	}
	ctx.viewMode = transcriptViewDetail
	detail := plainView(transcriptRenderer{}.renderTranscript(tr, ctx))
	assertInOrder(t, detail, "src/a.go", "package main", "src/b.go", "package main", "missing.go", "permission denied")
}

func TestRestoredTurnUsesRecordedCompletion(t *testing.T) {
	start := time.Now().Truncate(time.Second)
	msgs := []app.SessionMessageView{{Role: "user", Timestamp: start}, {Role: "assistant", Content: "answer", Timestamp: start.Add(time.Second), CompletedAt: start.Add(83 * time.Second)}}
	render := func() string {
		return plainView(transcriptRenderer{}.renderTranscript(transcriptFromSessionMessages(msgs, start.Add(24*time.Hour)), renderContext{width: 80}))
	}
	if got := render(); !strings.Contains(got, "Worked for 1m23s") {
		t.Fatal(got)
	}
	msgs[1].CompletedAt = time.Time{}
	if got := render(); strings.Contains(got, "Worked for") {
		t.Fatal(got)
	}
}

func TestEscStopsRunAndPreservesDraft(t *testing.T) {
	for _, early := range []bool{false, true} {
		name := "streaming"
		if early {
			name = "before dispatch"
		}
		t.Run(name, func(t *testing.T) {
			store, err := session.NewFileSessionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			stream := func(ctx context.Context, _ llm.Model, _ llm.Context, _ llm.StreamOptions) llm.EventStream {
				events := make(chan llm.StreamEvent, 1)
				events <- llm.StreamEvent{Kind: llm.StreamEventTextDelta, Delta: "partial"}
				go func() { <-ctx.Done(); close(events) }()
				return events
			}
			b := bus.New(8)
			d := app.NewDispatcher(app.DispatcherOptions{Bus: b, SessionStore: store, ToolRegistry: tool.NewRegistry(), Settings: app.AgentSettings{Model: llm.Model{ID: "test"}, StreamFn: stream}})
			m := newInteractiveModel(d, b, "cli:test", "test", "")
			defer m.shutdown()
			m.submitPrompt("question", "question")
			m.textInput.SetValue("keep this draft")
			esc := tea.KeyPressMsg{Code: tea.KeyEsc}
			if early {
				m.Update(esc)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			done := make(chan struct{})
			go func() { defer close(done); _ = d.Run(ctx) }()
			defer func() { cancel(); <-done }()
			for m.active {
				select {
				case ev := <-m.runtimeEvents:
					m.Update(runtimeEventMsg{ev})
					if !early && m.status == "responding" && !m.stopRequested {
						m.focus = focusTranscript
						m.Update(esc)
						if m.stopRequested || m.focus != focusInput {
							t.Fatal("Esc in history must restore input focus")
						}
						frame := m.spinnerIdx
						m.Update(spinnerTickMsg{})
						if m.spinnerIdx != frame || !strings.HasPrefix(plainView(m.statusLine(m.transcript.activeAssistant(), time.Second, 80)), "• responding") {
							t.Fatal("responding still animates")
						}
						m.Update(esc)
					}
				case <-ctx.Done():
					t.Fatal("Esc did not stop the run")
				}
			}
			a := m.transcript.activeAssistant()
			if m.quitting || m.textInput.Value() != "keep this draft" || a.status != assistantStatusCancelled || !strings.Contains(plainView(m.transcriptViewportText), "Stopped after") {
				t.Fatalf("unexpected state after Esc: %s", m.View().Content)
			}
			if !early && !strings.Contains(a.streamedText(), "partial") {
				t.Fatal("lost partial response")
			}
			history, err := store.GetOrCreate(m.sessionKey)
			if err != nil || len(history.Messages) < 2 || history.Messages[len(history.Messages)-1].CompletedAt.IsZero() {
				t.Fatalf("missing persisted completion: %v, %v", history, err)
			}
			old := m.runSubmittedAt
			m.submitPrompt("next", "next")
			m.Update(responseMsg{submittedAt: old, stopReason: llm.StopReasonAborted, content: "late cancellation"})
			if !m.active || m.transcript.activeAssistant().finalText != "" {
				t.Fatal("old cancellation ended the next turn")
			}
		})
	}
}

func TestAbortedToolNoLongerLooksActive(t *testing.T) {
	start := time.Now()
	m := newTestModel()
	m.beginTranscriptPrompt("run tests", start)
	a := m.transcript.activeAssistant()
	a.upsertToolStart("id", "shell", map[string]any{"command": "go test"}, start)
	m.finalizeTranscriptAssistantAt("", "", llm.StopReasonAborted, finalSourceRuntime, start.Add(2*time.Second))
	if a.hasRunningTool() {
		t.Fatal("aborted tool still running")
	}
	for _, mode := range []transcriptViewMode{transcriptViewNormal, transcriptViewDetail} {
		out := plainView(m.renderer.renderTranscript(m.transcript, renderContext{width: 80, viewMode: mode}))
		if !strings.Contains(out, "stopped") || strings.Contains(out, "running") {
			t.Fatal(out)
		}
	}
}
