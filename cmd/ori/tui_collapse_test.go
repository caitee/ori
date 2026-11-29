package main

import (
	"strings"
	"testing"
	"time"

	appcore "ori/internal/app"

	tea "charm.land/bubbletea/v2"
)

func finishedToolTurns() transcript {
	return transcriptFromSessionMessages([]appcore.SessionMessageView{
		{Role: "user", Content: "first"},
		{Role: "assistant", ToolCalls: []appcore.SessionToolCallView{
			{ID: "t1", Name: "shell", Arguments: map[string]any{"command": "lsof -nP -i :8088"}},
			{ID: "t2", Name: "shell", Arguments: map[string]any{"command": "ps -p 42016"}},
		}},
		{Role: "tool", ToolCallID: "t1", Name: "shell", Content: "stresst 42016"},
		{Role: "tool", ToolCallID: "t2", Name: "shell", Content: "boom", IsError: true},
		{Role: "assistant", Content: "first answer"},
		{Role: "user", Content: "second"},
		{Role: "assistant", ToolCalls: []appcore.SessionToolCallView{
			{ID: "t3", Name: "shell", Arguments: map[string]any{"command": "date"}},
		}},
		{Role: "tool", ToolCallID: "t3", Name: "shell", Content: "today"},
		{Role: "assistant", Content: "second answer"},
	}, time.Unix(1, 0))
}

func TestFinishedTurnsCollapseToolCalls(t *testing.T) {
	tests := []struct {
		name     string
		expanded bool
		want     []string
		absent   []string
	}{
		{
			name:   "collapsed",
			want:   []string{"✓ Used 2 tools · 1 failed\n", "first answer", "✓ Used 1 tool · ctrl+o to expand", "second answer"},
			absent: []string{"lsof", "Ran date"},
		},
		{
			name:     "expanded",
			expanded: true,
			want:     []string{"Ran lsof -nP -i :8088", "Run ps -p 42016", "first answer", "Ran date", "second answer"},
			absent:   []string{"Used 1 tool"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := plainView(transcriptRenderer{}.renderTranscript(finishedToolTurns(), renderContext{
				width: 100, viewMode: transcriptViewNormal, toolsExpanded: tt.expanded,
			}))
			out = trimLineEnds(out)
			assertInOrder(t, out, tt.want...)
			for _, a := range tt.absent {
				if strings.Contains(out, a) {
					t.Fatalf("output should not contain %q:\n%s", a, out)
				}
			}
		})
	}
}

func TestCtrlOTogglesToolDetails(t *testing.T) {
	m := newTestModel()
	m.active = false
	m.transcript = finishedToolTurns()
	m.initTranscriptViewport(100, 30)
	m.refreshTranscriptViewport()
	if strings.Contains(plainView(m.View().Content), "Ran date") {
		t.Fatal("tool calls should start collapsed")
	}
	m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	if !strings.Contains(plainView(m.View().Content), "Ran date") {
		t.Fatal("ctrl+o should expand tool calls")
	}
	m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	if strings.Contains(plainView(m.View().Content), "Ran date") {
		t.Fatal("ctrl+o again should collapse tool calls")
	}
}

func TestTimingSummaryIsIndented(t *testing.T) {
	asst := &assistantBlock{status: assistantStatusDone, createdAt: time.Unix(0, 0), completedAt: time.Unix(66, 0)}
	out := plainView(transcriptRenderer{}.renderAssistantBlock(asst, renderContext{width: 80}))
	if !strings.Contains(out, "\n  Worked for 1m6s") {
		t.Fatalf("timing summary should be indented:\n%s", out)
	}
}

func TestBlockContentSharesOneIndent(t *testing.T) {
	now := time.Unix(0, 0)
	var tr transcript
	tr.appendSystemBlock("system-1", systemLevelInfo, "New session started.", now)
	tr.appendCommandBlock("cmd-1", "/help", "plain body", "", "ready", now)
	out := plainView(transcriptRenderer{}.renderTranscript(tr, renderContext{width: 80, now: now}))
	for _, want := range []string{"\n  info · New session started.", "\n/help · ready\n  plain body"} {
		if !strings.Contains("\n"+out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func trimLineEnds(s string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return strings.Join(lines, "\n")
}

func TestAssistantContentStartsAfterBlankLine(t *testing.T) {
	out := trimLineEnds(plainView(transcriptRenderer{}.renderTranscript(finishedToolTurns(), renderContext{width: 100, viewMode: transcriptViewNormal})))
	if !strings.Contains(out, "✦ ori\n\n  ✓ Used 2 tools") || strings.Contains(out, "✦ ori\n\n\n") {
		t.Fatalf("expected exactly one blank line after the header:\n%s", out)
	}
}

func TestStatusLineIsIndented(t *testing.T) {
	m := newTestModel()
	m.active = false
	m.transcript = finishedToolTurns()
	last := m.transcript.blocks[len(m.transcript.blocks)-1]
	last.assistant.status = assistantStatusDone
	last.assistant.createdAt, last.assistant.completedAt = time.Unix(0, 0), time.Unix(28, 0)
	m.transcript.activeAssistantID = last.id
	m.initTranscriptViewport(100, 30)
	m.refreshTranscriptViewport()
	if out := plainView(m.View().Content); !strings.Contains(out, "\n  Done · 28s") {
		t.Fatalf("status line should be indented:\n%s", out)
	}
}

func TestLiveStatusLineStartsAtEdge(t *testing.T) {
	m := newTestModel()
	m.waiting = true
	m.status = "thinking"
	m.initTranscriptViewport(100, 10)
	out := plainView(m.View().Content)
	if !strings.Contains(out, "\n• thinking") && !strings.Contains(out, "\n"+spinnerFrames[0]+" thinking") {
		t.Fatalf("live status line should start at the edge:\n%s", out)
	}
}
