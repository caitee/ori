package app

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"ori/internal/bus"
	"ori/internal/errors"
	"ori/internal/skills"
)

// RegisterCommand adds or replaces a slash command handler.
func (d *Dispatcher) RegisterCommand(name string, h CommandHandler) {
	d.RegisterSlashCommand(Command{
		Name:  name,
		Scope: CommandScopeApp,
		Handler: func(ctx context.Context, d *Dispatcher, args string, inbound bus.InboundMessage) (*CommandResult, error) {
			text, err := h(ctx, d, args, inbound)
			if err != nil {
				return nil, err
			}
			return &CommandResult{Text: text}, nil
		},
	})
}

// RegisterSlashCommand adds or replaces a slash command and its aliases.
func (d *Dispatcher) RegisterSlashCommand(cmd Command) {
	cmd.Name = strings.TrimPrefix(strings.TrimSpace(cmd.Name), "/")
	if cmd.Name == "" {
		return
	}
	if cmd.Scope == "" {
		cmd.Scope = CommandScopeApp
	}
	d.commands[cmd.Name] = cmd
	for _, alias := range cmd.Aliases {
		alias = strings.TrimPrefix(strings.TrimSpace(alias), "/")
		if alias == "" {
			continue
		}
		aliasCmd := cmd
		aliasCmd.Name = alias
		d.commands[alias] = aliasCmd
	}
}

// ListCommands returns registered slash commands plus dynamic skill commands.
func (d *Dispatcher) ListCommands() []Command {
	seen := map[string]bool{}
	out := make([]Command, 0, len(d.commands))
	for _, cmd := range d.commands {
		if seen[cmd.Name] {
			continue
		}
		seen[cmd.Name] = true
		out = append(out, cmd)
	}
	for _, cmd := range skillCommands(d.skillLoader) {
		if seen[cmd.Name] {
			continue
		}
		seen[cmd.Name] = true
		out = append(out, cmd)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ExecuteCommand parses and executes a slash command. It returns handled=false
// when the input is not a registered command and not a dynamic skill command.
func (d *Dispatcher) ExecuteCommand(ctx context.Context, content string, inbound bus.InboundMessage) (*CommandResult, bool) {
	inbound.SessionKey = inbound.EffectiveSessionKey()
	result, handled := d.runCommand(ctx, content, inbound)
	if result != nil && result.ResetSession {
		if err := d.ResetSession(inbound.SessionKey); err != nil {
			return &CommandResult{Text: fmt.Sprintf("Could not reset session: %v", err)}, true
		}
	}
	if result != nil && result.Restart {
		d.requestRestart()
	}
	return result, handled
}

func (d *Dispatcher) runCommand(ctx context.Context, content string, inbound bus.InboundMessage) (*CommandResult, bool) {
	if !strings.HasPrefix(content, "/") {
		return nil, false
	}
	parts := splitCommand(content)
	cmd := strings.TrimPrefix(parts[0], "/")
	args := ""
	if len(parts) > 1 {
		args = parts[1]
	}
	if strings.HasPrefix(cmd, "skill:") {
		return d.executeSkillCommand(content), true
	}
	command, ok := d.commands[cmd]
	if !ok {
		return nil, false
	}
	if command.Handler == nil {
		return nil, false
	}
	resp, err := command.Handler(ctx, d, args, inbound)
	if err != nil {
		slog.Error("dispatcher: command error", "cmd", cmd, "error", err)
		return &CommandResult{Text: errors.FormatUserMessage(err)}, true
	}
	return resp, true
}

func (d *Dispatcher) executeSkillCommand(content string) *CommandResult {
	expanded, ok := skills.ExpandSkillCommand(d.skillLoader, content)
	if !ok {
		name := strings.TrimPrefix(splitCommand(content)[0], "/skill:")
		return &CommandResult{Text: fmt.Sprintf("Unknown skill: %s", name)}
	}
	return &CommandResult{PromptReplacement: expanded}
}

func (d *Dispatcher) outboundFromCommandResult(inbound bus.InboundMessage, result *CommandResult) *bus.OutboundMessage {
	if result == nil {
		return nil
	}
	content := result.Text
	if content == "" {
		content = result.Markdown
	}
	if content == "" && result.Status != "" {
		content = result.Status
	}
	if content == "" {
		return nil
	}
	return &bus.OutboundMessage{
		SessionKey: inbound.SessionKey,
		Channel:    inbound.Channel,
		ChatID:     inbound.ChatID,
		Content:    content,
		ReplyTo:    inbound.SenderID,
	}
}

// splitCommand splits "/name arg1 arg2" into ["/name", "arg1 arg2"].
func splitCommand(content string) []string {
	idx := strings.IndexByte(content, ' ')
	if idx == -1 {
		return []string{content}
	}
	return []string{content[:idx], strings.TrimSpace(content[idx+1:])}
}
