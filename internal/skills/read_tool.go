package skills

import (
	"context"
	"fmt"

	"ori/internal/llm"
	"ori/internal/tool"
)

type readTool struct{ loader *SkillLoader }

// NewReadTool exposes the instructions of model-invocable skills by catalog name.
func NewReadTool(loader *SkillLoader) tool.AgentTool { return &readTool{loader: loader} }

func (*readTool) Name() string  { return "read_skill" }
func (*readTool) Label() string { return "Read skill" }
func (*readTool) Description() string {
	return "Read the full instructions for a skill listed in Available Skills, by name."
}
func (*readTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
		"required":   []string{"name"},
	}
}
func (*readTool) ExecutionMode() tool.ExecutionMode                           { return tool.ExecutionDefault }
func (*readTool) PrepareArguments(raw map[string]any) (map[string]any, error) { return raw, nil }

func (t *readTool) Execute(_ context.Context, _ string, args map[string]any, _ tool.UpdateFn) (*tool.Result, error) {
	name, _ := args["name"].(string)
	skill := t.loader.LoadSkill(name)
	if skill == nil || !skill.Available || skill.DisableModelInvocation {
		return nil, fmt.Errorf("skill %q is unavailable for model invocation", name)
	}
	return &tool.Result{Content: []llm.Content{llm.TextContent{Text: formatSkillBody(skill)}}}, nil
}
