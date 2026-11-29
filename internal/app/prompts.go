package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"

	"ori/internal/llm"
	"ori/internal/prompts"
	"ori/internal/runtime"
	"ori/internal/skills"
)

func buildSystemPrompt(workspace string, loader *skills.SkillLoader) string {
	text := prompts.Agent()
	platform := text.POSIX
	if goruntime.GOOS == "windows" {
		platform = text.Windows
	}
	host := fmt.Sprintf("%s %s, Go %s", osToLabel(goruntime.GOOS), goruntime.GOARCH, goruntime.Version())
	parts := []string{text.System.Render(prompts.System{Runtime: host, Workspace: workspace, Platform: platform})}
	if workspace != "" {
		var files []string
		for _, name := range []string{"AGENTS.md", "SOUL.md", "USER.md", "TOOLS.md"} {
			if data, err := os.ReadFile(filepath.Join(workspace, name)); err == nil {
				files = append(files, text.WorkspaceFile.Render(prompts.WorkspaceFile{Name: name, Content: string(data)}))
			}
		}
		if len(files) > 0 {
			parts = append(parts, strings.Join(files, "\n\n"))
		}
	}
	if loader != nil {
		if summary := loader.BuildSkillsSummary(); summary != "" {
			parts = append(parts, summary)
		}
		if body := strings.TrimSpace(loader.LoadSkillsForContext(loader.GetAlwaysSkills())); body != "" {
			parts = append(parts, prompts.Skills().AlwaysOn.Render(body))
		}
	}
	return strings.Join(parts, "\n\n---\n\n")
}

func osToLabel(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return goos
	}
}

// TurnContext attaches the time of each user turn to its input.
// Historical turns keep their original context on tool rounds and after reload.
func TurnContext(channel, chatID string) runtime.TransformContext {
	return func(_ context.Context, msgs []runtime.AgentMessage) ([]runtime.AgentMessage, error) {
		out := slices.Clone(msgs)
		for i, msg := range msgs {
			raw, _ := runtime.Unwrap(msg)
			user, ok := raw.(llm.UserMessage)
			if !ok || user.Timestamp.IsZero() { // Older transcripts have no recorded time.
				continue
			}
			metadata := prompts.Context().Turn.Render(user.Timestamp.Format("2006-01-02 15:04 (Monday) (-07:00)"))
			if channel != "" && chatID != "" {
				metadata += "\n" + prompts.Context().Route.Render(prompts.Route{Channel: channel, ChatID: chatID})
			}
			user.Content = append([]llm.Content{llm.TextContent{Text: metadata + "\n\n"}}, user.Content...)
			out[i] = runtime.WrapLLM(user)
		}
		return out, nil
	}
}
