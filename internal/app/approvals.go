package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"ori/internal/bus"
	"ori/internal/tool/shell"
)

// DefaultApprovalTimeout bounds how long a command waits for the user.
const DefaultApprovalTimeout = 10 * time.Minute

// ApprovalPrompt is the payload of an outbound approval request, stored under
// bus.OutboundMetadataApproval. Interactive clients render it and answer with
// CommandApprovals.Resolve; chat channels show the message text instead.
type ApprovalPrompt struct {
	// Done closes when this request expires, is cancelled, or has been answered.
	Done    <-chan struct{} `json:"-"`
	ID      string
	Command string
	Reasons []string
	// Rules can be approved for the rest of the conversation. Empty means the
	// command can only be approved once.
	Rules []string
}

// CommandApprovals sends shell approval requests to the conversation that
// started the tool call and remembers rules approved for each session.
type CommandApprovals struct {
	publish func(context.Context, bus.OutboundMessage) error
	timeout time.Duration

	mu      sync.Mutex
	nextID  uint64
	pending []*pendingApproval
	rules   map[string][]shell.Rule
}

type pendingApproval struct {
	prompt ApprovalPrompt
	origin bus.Origin
	rules  []shell.Rule
	answer chan shell.ApprovalDecision
}

// NewCommandApprovals returns an approver that publishes requests with publish.
func NewCommandApprovals(publish func(context.Context, bus.OutboundMessage) error, timeout time.Duration) *CommandApprovals {
	return &CommandApprovals{publish: publish, timeout: timeout, rules: map[string][]shell.Rule{}}
}

// ApprovedRules returns the rules approved for the conversation in ctx.
func (c *CommandApprovals) ApprovedRules(ctx context.Context) []shell.Rule {
	origin, ok := bus.OriginFrom(ctx)
	if !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.rules[origin.SessionKey])
}

// RequestApproval asks the conversation in ctx and waits for its answer.
func (c *CommandApprovals) RequestApproval(ctx context.Context, req shell.ApprovalRequest) (shell.ApprovalDecision, error) {
	origin, ok := bus.OriginFrom(ctx)
	if !ok || origin.Channel == "" {
		return shell.ApprovalDenied, fmt.Errorf("no conversation is available to approve the command")
	}
	c.mu.Lock()
	c.nextID++
	done := make(chan struct{})
	defer close(done)
	p := &pendingApproval{
		prompt: ApprovalPrompt{Done: done, ID: fmt.Sprintf("approval-%d", c.nextID), Command: req.Command, Reasons: req.Reasons},
		origin: origin,
		rules:  req.Rules,
		answer: make(chan shell.ApprovalDecision, 1),
	}
	for _, r := range req.Rules {
		p.prompt.Rules = append(p.prompt.Rules, r.String())
	}
	c.pending = append(c.pending, p)
	c.mu.Unlock()
	defer c.remove(p)

	msg := bus.OutboundMessage{
		Channel:    origin.Channel,
		ChatID:     origin.ChatID,
		SessionKey: origin.SessionKey,
		ReplyTo:    origin.SenderID,
		Content:    approvalText(p.prompt),
		Metadata:   map[string]any{bus.OutboundMetadataApproval: p.prompt},
	}
	if err := c.publish(ctx, msg); err != nil {
		return shell.ApprovalDenied, fmt.Errorf("send approval request: %w", err)
	}

	timer := time.NewTimer(c.timeout)
	defer timer.Stop()
	select {
	case decision := <-p.answer:
		return decision, nil
	case <-timer.C:
		return shell.ApprovalDenied, fmt.Errorf("no answer within %s", c.timeout)
	case <-ctx.Done():
		return shell.ApprovalDenied, ctx.Err()
	}
}

func (c *CommandApprovals) remove(p *pendingApproval) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = slices.DeleteFunc(c.pending, func(q *pendingApproval) bool { return q == p })
}

// Resolve answers the request with id. It reports false when the request is
// no longer waiting.
func (c *CommandApprovals) Resolve(id string, decision shell.ApprovalDecision) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.pending, func(p *pendingApproval) bool { return p.prompt.ID == id })
	if i < 0 {
		return false
	}
	c.answerLocked(i, decision)
	return true
}

// Waiting reports whether the request with id still waits for an answer.
func (c *CommandApprovals) Waiting(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.pending, func(p *pendingApproval) bool { return p.prompt.ID == id })
}

// ResolveOldest answers the oldest request that from may answer: one from the
// same session that the same sender started, or that no sender started.
func (c *CommandApprovals) ResolveOldest(from bus.Origin, decision shell.ApprovalDecision) (ApprovalPrompt, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.pending, func(p *pendingApproval) bool {
		return p.origin.SessionKey == from.SessionKey && (p.origin.SenderID == "" || p.origin.SenderID == from.SenderID)
	})
	if i < 0 {
		return ApprovalPrompt{}, false
	}
	prompt := c.pending[i].prompt
	c.answerLocked(i, decision)
	return prompt, true
}

// answerLocked delivers decision and removes the request. Caller holds c.mu.
func (c *CommandApprovals) answerLocked(i int, decision shell.ApprovalDecision) {
	p := c.pending[i]
	c.pending = slices.Delete(c.pending, i, i+1)
	if decision == shell.ApprovalForSession {
		if len(p.rules) == 0 {
			decision = shell.ApprovalOnce
		} else {
			key := p.origin.SessionKey
			for _, r := range p.rules {
				if !slices.ContainsFunc(c.rules[key], func(have shell.Rule) bool { return slices.Equal(have.Words, r.Words) }) {
					c.rules[key] = append(c.rules[key], r)
				}
			}
		}
	}
	p.answer <- decision
}

// ForgetSession drops the rules approved for a session.
func (c *CommandApprovals) ForgetSession(sessionKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.rules, sessionKey)
}

func approvalText(p ApprovalPrompt) string {
	var b strings.Builder
	b.WriteString("Ori wants to run a command that needs your approval:\n\n")
	b.WriteString(p.Command)
	b.WriteString("\n\nWhy: ")
	b.WriteString(strings.Join(p.Reasons, "; "))
	b.WriteString("\n\nReply /allow to run it once")
	if len(p.Rules) > 0 {
		fmt.Fprintf(&b, ", /allow session to also allow %s for the rest of this conversation", quoteRules(p.Rules))
	}
	b.WriteString(", or /deny to block it.")
	return b.String()
}

func quoteRules(rules []string) string {
	quoted := make([]string, len(rules))
	for i, r := range rules {
		quoted[i] = `"` + r + `"`
	}
	return strings.Join(quoted, ", ")
}
