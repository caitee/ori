package spawn

import (
	"context"
	"fmt"

	"ori/internal/llm"
	"ori/internal/tool"
)

// SpawnTool delegates background work to the application.
type SpawnTool struct {
	spawn func(context.Context, string, string) (string, error)
}

// NewSpawnTool binds the scheduler used by foreground agents.
func NewSpawnTool(spawn func(context.Context, string, string) (string, error)) *SpawnTool {
	return &SpawnTool{spawn: spawn}
}

func (t *SpawnTool) Name() string { return "spawn" }
func (t *SpawnTool) Description() string {
	return "Spawn a background subagent to execute a complex or long-running task. Use when a task is independent, time-consuming, or can run in parallel. The subagent works autonomously and notifies when done. For quick tasks or tightly-coupled work, prefer direct execution."
}
func (t *SpawnTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task":  map[string]any{"type": "string", "description": "Detailed task description for the subagent to execute"},
			"label": map[string]any{"type": "string", "description": "Optional short label to identify the task"},
		},
		"required": []any{"task"},
		"examples": []any{
			map[string]any{"task": "Analyze the codebase and identify potential refactoring opportunities in the main modules", "label": "code-review"},
			map[string]any{"task": "Search for information about Go best practices and summarize key findings", "label": "research"},
		},
	}
}

func (t *SpawnTool) Label() string                                               { return "Spawn" }
func (t *SpawnTool) ExecutionMode() tool.ExecutionMode                           { return tool.ExecutionDefault }
func (t *SpawnTool) PrepareArguments(raw map[string]any) (map[string]any, error) { return raw, nil }

func (t *SpawnTool) Execute(ctx context.Context, _ string, params map[string]any, _ tool.UpdateFn) (*tool.Result, error) {
	task, ok := params["task"].(string)
	if !ok || task == "" {
		return nil, fmt.Errorf("task is required")
	}

	label, _ := params["label"].(string)
	reply, err := t.spawn(ctx, task, label)
	if err != nil {
		return nil, err
	}
	return &tool.Result{Content: []llm.Content{llm.TextContent{Text: reply}}, Details: reply}, nil
}
