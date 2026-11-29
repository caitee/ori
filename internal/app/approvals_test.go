package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"ori/internal/bus"
	"ori/internal/tool/shell"
)

func newTestApprovals(timeout time.Duration) (*CommandApprovals, chan bus.OutboundMessage) {
	sent := make(chan bus.OutboundMessage, 4)
	return NewCommandApprovals(func(_ context.Context, msg bus.OutboundMessage) error {
		sent <- msg
		return nil
	}, timeout), sent
}

var testOrigin = bus.Origin{Channel: "telegram", ChatID: "c1", SessionKey: "telegram:c1", SenderID: "alice"}

func requestAsync(c *CommandApprovals, ctx context.Context, req shell.ApprovalRequest) chan shell.ApprovalDecision {
	out := make(chan shell.ApprovalDecision, 1)
	go func() {
		d, _ := c.RequestApproval(bus.WithOrigin(ctx, testOrigin), req)
		out <- d
	}()
	return out
}

func TestCommandApprovalsRoutesRequestToOrigin(t *testing.T) {
	c, sent := newTestApprovals(time.Minute)
	rule, _ := shell.ParseRule("make build")
	result := requestAsync(c, context.Background(), shell.ApprovalRequest{Command: "make build", Reasons: []string{"not allowed"}, Rules: []shell.Rule{rule}})

	msg := <-sent
	prompt, ok := msg.Metadata[bus.OutboundMetadataApproval].(ApprovalPrompt)
	if !ok || msg.Channel != "telegram" || msg.ChatID != "c1" || msg.SessionKey != "telegram:c1" {
		t.Fatalf("request routed to %+v", msg)
	}
	if !strings.Contains(msg.Content, "/allow session") || !strings.Contains(msg.Content, "make build") {
		t.Fatalf("request text = %q", msg.Content)
	}

	if _, ok := c.ResolveOldest(bus.Origin{SessionKey: "telegram:c1", SenderID: "mallory"}, shell.ApprovalOnce); ok {
		t.Fatal("another sender must not answer the request")
	}
	if _, ok := c.ResolveOldest(bus.Origin{SessionKey: "telegram:other", SenderID: "alice"}, shell.ApprovalOnce); ok {
		t.Fatal("another session must not answer the request")
	}
	got, ok := c.ResolveOldest(bus.Origin{SessionKey: "telegram:c1", SenderID: "alice"}, shell.ApprovalForSession)
	if !ok || got.ID != prompt.ID {
		t.Fatalf("ResolveOldest = %+v, %v", got, ok)
	}
	if d := <-result; d != shell.ApprovalForSession {
		t.Fatalf("decision = %v", d)
	}
	rules := c.ApprovedRules(bus.WithOrigin(context.Background(), testOrigin))
	if len(rules) != 1 || rules[0].String() != "make build" {
		t.Fatalf("approved rules = %v", rules)
	}
	c.ForgetSession(testOrigin.SessionKey)
	if rules := c.ApprovedRules(bus.WithOrigin(context.Background(), testOrigin)); len(rules) != 0 {
		t.Fatalf("rules after ForgetSession = %v", rules)
	}
}

func TestCommandApprovalsSessionWithoutRulesRunsOnce(t *testing.T) {
	c, sent := newTestApprovals(time.Minute)
	result := requestAsync(c, context.Background(), shell.ApprovalRequest{Command: "rm -rf build"})
	prompt := (<-sent).Metadata[bus.OutboundMetadataApproval].(ApprovalPrompt)
	if !c.Resolve(prompt.ID, shell.ApprovalForSession) {
		t.Fatal("Resolve returned false")
	}
	if d := <-result; d != shell.ApprovalOnce {
		t.Fatalf("decision = %v; want once", d)
	}
	if c.Resolve(prompt.ID, shell.ApprovalOnce) {
		t.Fatal("a request can only be answered once")
	}
}

func TestCommandApprovalsDeniesOnTimeoutAndCancel(t *testing.T) {
	c, sent := newTestApprovals(20 * time.Millisecond)
	if d := <-requestAsync(c, context.Background(), shell.ApprovalRequest{Command: "make"}); d != shell.ApprovalDenied {
		t.Fatalf("timeout decision = %v", d)
	}
	<-sent

	c, sent = newTestApprovals(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	result := requestAsync(c, ctx, shell.ApprovalRequest{Command: "make"})
	id := (<-sent).Metadata[bus.OutboundMetadataApproval].(ApprovalPrompt).ID
	if !c.Waiting(id) {
		t.Fatal("request should be waiting before it is answered")
	}
	cancel()
	if d := <-result; d != shell.ApprovalDenied {
		t.Fatalf("cancel decision = %v", d)
	}
	if c.Waiting(id) {
		t.Fatal("cancelled request should no longer be waiting")
	}
	if _, ok := c.ResolveOldest(testOrigin, shell.ApprovalOnce); ok {
		t.Fatal("cancelled request should no longer be pending")
	}
}

func TestCommandApprovalsRequiresOrigin(t *testing.T) {
	c, _ := newTestApprovals(time.Minute)
	if _, err := c.RequestApproval(context.Background(), shell.ApprovalRequest{Command: "make"}); err == nil {
		t.Fatal("expected an error without a conversation")
	}
}

func TestAllowAndDenyCommands(t *testing.T) {
	c, sent := newTestApprovals(time.Minute)
	d := &Dispatcher{approvals: c}
	inbound := bus.InboundMessage{Channel: "telegram", ChatID: "c1", SessionKey: "telegram:c1", SenderID: "alice"}

	res, err := handleAllow(context.Background(), d, "", inbound)
	if err != nil || !strings.Contains(res.Text, "No command") {
		t.Fatalf("allow with nothing pending = %+v, %v", res, err)
	}

	result := requestAsync(c, context.Background(), shell.ApprovalRequest{Command: "make"})
	<-sent
	res, _ = handleAllow(context.Background(), d, "", inbound)
	if d := <-result; d != shell.ApprovalOnce || !strings.Contains(res.Text, "Allowed once") {
		t.Fatalf("allow = %v, %q", d, res.Text)
	}

	result = requestAsync(c, context.Background(), shell.ApprovalRequest{Command: "make"})
	<-sent
	res, _ = handleDeny(context.Background(), d, "", inbound)
	if d := <-result; d != shell.ApprovalDenied || !strings.Contains(res.Text, "Blocked") {
		t.Fatalf("deny = %v, %q", d, res.Text)
	}
}
