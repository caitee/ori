package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"runtime"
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
	resolveApproval(approvals, appcore.ApprovalPrompt{ID: "gone"}, shell.ApprovalOnce, &out)
	if !strings.Contains(out.String(), "already expired") {
		t.Fatalf("output should report the expired request:\n%s", out.String())
	}

	out.Reset()
	resolveApproval(approvals, appcore.ApprovalPrompt{ID: "gone"}, shell.ApprovalDenied, &out)
	if strings.Contains(out.String(), "expired") {
		t.Fatalf("a denial needs no expiry notice:\n%s", out.String())
	}
}

// Wait until the prompt is visible before cancelling the blocked terminal read.
func TestApprovalWaitCanBeInterrupted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows reader requires a real console handle")
	}
	for _, reason := range []string{"restart", "cancel", "expired"} {
		t.Run(reason, func(t *testing.T) {
			input, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			defer writer.Close()
			terminal := approvalInput{file: input}
			defer terminal.close()
			rd, wr := io.Pipe()
			defer rd.Close()
			defer wr.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			restart, expired := make(chan struct{}), make(chan struct{})
			finished := make(chan error, 1)
			go func() {
				decision, err := terminal.ask(ctx, restart, appcore.ApprovalPrompt{Command: "make", Done: expired}, wr, true)
				if decision != shell.ApprovalDenied {
					t.Errorf("unexpected decision: %v", decision)
				}
				finished <- err
			}()
			output := bufio.NewReader(rd)
			if _, err := readUntilPrompt(output); err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "restart":
				close(restart)
			case "cancel":
				cancel()
			case "expired":
				close(expired)
			}
			select {
			case err := <-finished:
				if (err == nil) != (reason == "expired") {
					t.Fatalf("interrupted by %s: %v", reason, err)
				}
			case <-time.After(time.Second):
				t.Fatal("still waiting for a newline")
			}
		})
	}
}

func readUntilPrompt(r *bufio.Reader) (string, error) {
	var text strings.Builder
	for !strings.HasSuffix(text.String(), "deny: ") {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		text.WriteByte(b)
	}
	return text.String(), nil
}
