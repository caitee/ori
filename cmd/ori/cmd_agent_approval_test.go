package main

import (
	"bufio"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	appcore "ori/internal/app"
	"ori/internal/bus"
	"ori/internal/tool/shell"
)

func TestAskApprovalKeepsTypedAheadInput(t *testing.T) {
	in := bufio.NewReader(strings.NewReader("y\na\n"))
	prompt := appcore.ApprovalPrompt{ID: "1", Command: "make build", Rules: []string{"make build"}}
	if d := askApproval(prompt, in, io.Discard, true); d != shell.ApprovalOnce {
		t.Fatalf("first decision = %v; want once", d)
	}
	if d := askApproval(prompt, in, io.Discard, true); d != shell.ApprovalForSession {
		t.Fatalf("second decision = %v; want session", d)
	}
}

func TestAskApprovalDeniesWithoutTerminal(t *testing.T) {
	in := bufio.NewReader(strings.NewReader("y\n"))
	if d := askApproval(appcore.ApprovalPrompt{ID: "1", Command: "make"}, in, io.Discard, false); d != shell.ApprovalDenied {
		t.Fatalf("decision = %v; want denied", d)
	}
}

func TestAnswerApprovalReportsExpiredRequest(t *testing.T) {
	approvals := appcore.NewCommandApprovals(func(context.Context, bus.OutboundMessage) error { return nil }, time.Minute)
	var out strings.Builder
	answerApproval(approvals, appcore.ApprovalPrompt{ID: "gone", Command: "make"}, bufio.NewReader(strings.NewReader("y\n")), &out, true)
	if !strings.Contains(out.String(), "already expired") {
		t.Fatalf("output should report the expired request:\n%s", out.String())
	}

	out.Reset()
	answerApproval(approvals, appcore.ApprovalPrompt{ID: "gone", Command: "make"}, bufio.NewReader(strings.NewReader("n\n")), &out, true)
	if strings.Contains(out.String(), "expired") {
		t.Fatalf("a denial needs no expiry notice:\n%s", out.String())
	}
}
