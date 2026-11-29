package shell

import (
	"context"
	"os"
	"testing"

	"ori/internal/errors"
)

type fakeApprover struct {
	decision ApprovalDecision
	requests []ApprovalRequest
	rules    []Rule
}

func (f *fakeApprover) ApprovedRules(context.Context) []Rule { return f.rules }

func (f *fakeApprover) RequestApproval(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	f.requests = append(f.requests, req)
	if f.decision == ApprovalForSession {
		f.rules = append(f.rules, req.Rules...)
	}
	return f.decision, nil
}

func TestPolicyHook(t *testing.T) {
	policy, err := NewPolicy(nil, []string{"rm"})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name         string
		command      string
		approver     *fakeApprover
		wantErr      errors.Code
		wantRequests int
	}{
		{"allowed runs without asking", "ls", &fakeApprover{}, "", 0},
		{"denied never asks", "ls; rm x", &fakeApprover{decision: ApprovalOnce}, errors.CodeToolNotAllowed, 0},
		{"approved once", "make", &fakeApprover{decision: ApprovalOnce}, "", 1},
		{"rejected by user", "make", &fakeApprover{decision: ApprovalDenied}, errors.CodeToolApprovalDenied, 1},
		{"no approver", "make", nil, errors.CodeToolNotAllowed, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var approver Approver
			if tt.approver != nil {
				approver = tt.approver
			}
			_, err := PolicyHook(policy, approver)(context.Background(), ShellSpawnContext{Command: tt.command})
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && !hasCode(err, tt.wantErr) {
				t.Fatalf("error = %v; want code %s", err, tt.wantErr)
			}
			if tt.approver != nil && len(tt.approver.requests) != tt.wantRequests {
				t.Fatalf("requests = %d; want %d", len(tt.approver.requests), tt.wantRequests)
			}
		})
	}
}

func TestPolicyHookRemembersSessionApproval(t *testing.T) {
	policy, _ := NewPolicy(nil, nil)
	approver := &fakeApprover{decision: ApprovalForSession}
	hook := PolicyHook(policy, approver)
	for _, command := range []string{"make build", "make build", "make test"} {
		if _, err := hook(context.Background(), ShellSpawnContext{Command: command}); err != nil {
			t.Fatalf("%q: %v", command, err)
		}
	}
	if len(approver.requests) != 2 {
		t.Fatalf("requests = %d; want 2 (make build once, make test once)", len(approver.requests))
	}
}

func TestShellToolRejectsBeforeRunning(t *testing.T) {
	policy, _ := NewPolicy(nil, []string{"touch"})
	st := NewShellTool(ShellToolOptions{SpawnHook: PolicyHook(policy, nil)})
	marker := t.TempDir() + "/ran"
	if _, err := st.Execute(context.Background(), "id1", map[string]any{"command": "echo ok && touch " + marker}, nil); err == nil {
		t.Fatal("denied command should fail")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("denied command ran: stat error = %v", err)
	}
	if _, err := st.Execute(context.Background(), "id1", map[string]any{"command": "echo ok"}, nil); err != nil {
		t.Fatalf("read-only command should run: %v", err)
	}
}

func hasCode(err error, code errors.Code) bool {
	structured, ok := err.(*errors.Error)
	return ok && structured.Code == code
}
