package shell

import (
	"context"
	"fmt"
	"strings"

	"ori/internal/errors"
)

// ApprovalDecision is the user's answer to an approval request.
type ApprovalDecision int

const (
	// ApprovalDenied blocks the command.
	ApprovalDenied ApprovalDecision = iota
	// ApprovalOnce runs the command this time only.
	ApprovalOnce
	// ApprovalForSession runs the command and remembers the request rules for
	// the rest of the conversation.
	ApprovalForSession
)

// ApprovalRequest describes a command waiting for the user's approval.
type ApprovalRequest struct {
	Command string
	Cwd     string
	Reasons []string
	// Rules may be approved for the conversation. Empty means the user can
	// only approve this single run.
	Rules []Rule
}

// Approver asks the user about commands the policy does not allow outright.
type Approver interface {
	// ApprovedRules returns rules approved earlier in the conversation of ctx.
	ApprovedRules(ctx context.Context) []Rule
	// RequestApproval blocks until the user answers or ctx ends. When the user
	// answers ApprovalForSession the approver remembers req.Rules.
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// PolicyHook enforces policy before each command. Commands that need approval
// go to approver; with a nil approver they are rejected.
func PolicyHook(policy *Policy, approver Approver) ShellSpawnHook {
	return func(ctx context.Context, spawn ShellSpawnContext) (ShellSpawnContext, error) {
		var approved []Rule
		if approver != nil {
			approved = approver.ApprovedRules(ctx)
		}
		assessment := policy.Assess(spawn.Command, approved)
		switch assessment.Verdict {
		case VerdictAllow:
			return spawn, nil
		case VerdictDeny:
			return spawn, commandError(errors.CodeToolNotAllowed, "Command blocked by policy", spawn.Command, assessment.Reasons)
		}
		if approver == nil {
			return spawn, commandError(errors.CodeToolNotAllowed, "Command needs approval, but no one is available to approve it. Add an exec allow rule to run it unattended", spawn.Command, assessment.Reasons)
		}
		decision, err := approver.RequestApproval(ctx, ApprovalRequest{
			Command: spawn.Command, Cwd: spawn.Cwd, Reasons: assessment.Reasons, Rules: assessment.Rules,
		})
		if err != nil {
			return spawn, errors.Wrap(err, errors.CategoryTool, errors.SeverityWarning, errors.CodeToolApprovalDenied,
				"Command approval failed: "+err.Error(), map[string]any{"tool": "shell", "command": spawn.Command}, true)
		}
		if decision == ApprovalDenied {
			return spawn, commandError(errors.CodeToolApprovalDenied, "The user denied this command. Do not retry it; ask the user how to proceed", spawn.Command, assessment.Reasons)
		}
		return spawn, nil
	}
}

func commandError(code errors.Code, message, command string, reasons []string) error {
	text := fmt.Sprintf("%s.\nCommand: %s", message, command)
	if len(reasons) > 0 {
		text += "\nReason: " + strings.Join(reasons, "; ")
	}
	return errors.Wrap(nil, errors.CategoryTool, errors.SeverityWarning, code, text,
		map[string]any{"tool": "shell", "command": command, "reasons": reasons}, true)
}
