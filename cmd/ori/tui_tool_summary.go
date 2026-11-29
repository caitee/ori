package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

func groupableTool(tool *toolCallSegment) bool {
	if tool == nil || tool.status != toolStatusDone || tool.orphan {
		return false
	}
	switch tool.name {
	case "read_file", "grep", "find":
		return true
	}
	return false
}

// toolAction names the operation using only its public identifying arguments.
func toolAction(tool *toolCallSegment) string {
	running := tool.status == toolStatusRunning || tool.status == toolStatusPending
	verb := func(active, past, failed string) string {
		if tool.status == toolStatusError || tool.status == toolStatusStopped {
			return failed
		}
		if running {
			return active
		}
		return past
	}
	arg := func(key string) string {
		v, _ := tool.args[key].(string)
		return strings.Join(strings.Fields(v), " ")
	}
	path := arg("path")
	var action, target string
	switch tool.name {
	case "read_file":
		action, target = verb("Reading", "Read", "Read"), path
		if path != "" {
			target = filepath.Base(path)
		}
	case "edit_file":
		action, target = verb("Editing", "Edited", "Edit"), path
	case "write_file":
		action, target = verb("Writing", "Wrote", "Write"), path
	case "list_dir":
		action, target = verb("Listing", "Listed", "List"), path
	case "grep", "find":
		action, target = verb("Searching for", "Searched for", "Search for"), arg("pattern")
		if path != "" {
			target += " in " + path
		}
	case "shell":
		action, target = verb("Running", "Ran", "Run"), firstNonEmpty(arg("command"), arg("cmd"))
		if running && tool.awaitingApproval {
			action = "Waiting for approval to run"
		}
	default:
		action, target = firstNonEmpty(tool.name, "tool"), firstNonEmpty(path, arg("query"))
	}
	if tool.orphan {
		action += " (orphan)"
	}
	return strings.TrimSpace(action + " " + target)
}

// renderCollapsedTools summarizes the tool calls of a finished turn as one line.
func renderCollapsedTools(segments []assistantSegment, ctx renderContext) string {
	var calls, failed, stopped int
	for _, seg := range segments {
		if seg.kind != segmentKindTool || seg.tool == nil {
			continue
		}
		calls++
		switch seg.tool.status {
		case toolStatusError:
			failed++
		case toolStatusStopped:
			stopped++
		}
	}
	line := fmt.Sprintf("✓ Used %d tool", calls)
	if calls != 1 {
		line += "s"
	}
	if failed > 0 {
		line += fmt.Sprintf(" · %d failed", failed)
	}
	if stopped > 0 {
		line += fmt.Sprintf(" · %d stopped", stopped)
	}
	if ctx.latestTurn {
		line += " · ctrl+o to expand"
	}
	return toolDoneStyle.Render(fitLine(line, ctx.width))
}

func renderToolGroup(group []assistantSegment, width int) string {
	first, second := group[0].tool, group[1].tool
	summary := toolAction(first)
	if first.name == "read_file" {
		path, _ := second.args["path"].(string)
		if path != "" {
			summary += ", " + filepath.Base(path)
		}
		summary += fmt.Sprintf(" · %d reads", len(group))
	} else {
		summary += ", " + strings.TrimPrefix(toolAction(second), "Searched for ")
		summary += fmt.Sprintf(" · %d searches", len(group))
	}
	return toolDoneStyle.Render(fitLine("✓ "+strings.Join(strings.Fields(summary), " "), width))
}

func (r transcriptRenderer) renderToolSummarySegment(tool *toolCallSegment, ctx renderContext) string {
	icon, style := "●", toolPulseStyle
	switch tool.status {
	case toolStatusDone:
		icon, style = "✓", toolDoneStyle
	case toolStatusError:
		icon, style = "✗", toolErrorStyle
	case toolStatusStopped:
		icon, style = "–", waitingStyle
	case toolStatusPending:
		icon, style = "○", toolEntryStyle
	}
	if tool.awaitingApproval && tool.status == toolStatusRunning {
		icon, style = "◇", approvalToolStyle
	}
	line := icon + " " + toolAction(tool)
	if tool.status == toolStatusStopped {
		line += " · stopped"
	}
	if tool.durationMs >= 1000 && isSettledToolStatus(tool.status) {
		line += " · " + turnDuration(time.Duration(tool.durationMs)*time.Millisecond)
	}
	out := style.Render(fitLine(line, ctx.width))
	if tool.status == toolStatusError {
		reason := strings.TrimSpace(tool.result)
		if tool.name == "shell" {
			// The shell appends its exit or timeout diagnostic after the output.
			if _, diagnostic, ok := strings.Cut(reason, "\n\n[Command "); ok {
				reason = "[Command " + diagnostic
			}
		}
		if reason != "" {
			line, _, _ := strings.Cut(reason, "\n")
			out += "\n" + toolErrorStyle.Render(fitPrefixedLine("  │ Error: ", line, ctx.width))
		}
	}
	return out
}
