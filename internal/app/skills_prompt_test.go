package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/skills"
)

func TestBuildSystemPromptIncludesSkillSummaryAndAlwaysSkills(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ori-skill-prompt-test")
	if err != nil {
		t.Fatalf("tempdir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	workspace := filepath.Join(tmpDir, "workspace")
	writeAppSkillFile(t, filepath.Join(workspace, "skills", "regular", "SKILL.md"), `---
name: regular
description: "Regular skill"
---

# Regular Skill

Regular body should stay out of the prompt summary.
`)
	writeAppSkillFile(t, filepath.Join(workspace, "skills", "always-on", "SKILL.md"), `---
name: always-on
description: "Always-on skill"
always: true
---

# Always-On Skill

Always body should be injected.
`)

	loader := skills.NewSkillLoader(filepath.Join(workspace, "skills"), filepath.Join(tmpDir, "no-builtins"))
	prompt := buildSystemPrompt(workspace, loader)

	if !strings.Contains(prompt, "<skills>") || !strings.Contains(prompt, "Regular skill") {
		t.Fatalf("expected skill summary in system prompt, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "Regular body should stay out") {
		t.Fatalf("did not expect regular skill body in prompt, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "# Always-On Skill") || !strings.Contains(prompt, "Always body should be injected.") {
		t.Fatalf("expected always skill body in prompt, got:\n%s", prompt)
	}
}

func writeAppSkillFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write skill file: %v", err)
	}
}

func TestReadSkillFromModelCatalog(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	a, err := New(&config.Config{Agents: config.AgentDefaults{Workspace: dir}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	read := func(name string) (string, error) {
		result, err := a.ToolRegistry.Execute(t.Context(), "read_skill", "1", map[string]any{"name": name}, nil)
		if err != nil {
			return "", err
		}
		return result.Content[0].(llm.TextContent).Text, nil
	}
	prompt := buildSystemPrompt(dir, a.SkillLoader)
	if !strings.Contains(prompt, "read_skill") || !strings.Contains(prompt, "<name>cron</name>") {
		t.Fatal("prompt missing model-facing skill instructions")
	}
	body, err := read("cron")
	if err != nil || !strings.Contains(body, "# Cron") {
		t.Fatalf("embedded skill: %q, %v", body, err)
	}
	path := filepath.Join(dir, "skills", "cron", "SKILL.md")
	writeAppSkillFile(t, path, "---\nname: cron\ndescription: Local override\n---\nWorkspace instructions")
	body, err = read("cron")
	if err != nil || !strings.Contains(body, "Workspace instructions") || !strings.Contains(body, path) {
		t.Fatalf("workspace override: %q, %v", body, err)
	}
	a.SkillLoader.SetDisabled([]string{"cron"})
	if _, err := read("cron"); err == nil {
		t.Error("model could load a disabled skill")
	}
	writeAppSkillFile(t, filepath.Join(dir, "skills", "manual", "SKILL.md"), "---\nname: manual\ndescription: Manual skill\ndisable-model-invocation: true\n---\nManual instructions")
	if _, err := read("manual"); err == nil {
		t.Error("model could load a manual-only skill")
	}
	if manual, ok := skills.ExpandSkillCommand(a.SkillLoader, "/skill:manual"); !ok || !strings.Contains(manual, "Manual instructions") {
		t.Error("explicit invocation lost the skill body")
	}
}

func TestWorkspacePromptTreatsTemplateSyntaxAsContent(t *testing.T) {
	dir := t.TempDir()
	content := "User rule: {{.Workspace}}"
	writeAppSkillFile(t, filepath.Join(dir, "AGENTS.md"), content)
	prompt := buildSystemPrompt(dir, nil)
	if !strings.Contains(prompt, dir) || !strings.Contains(prompt, content) {
		t.Fatalf("workspace context was lost or reinterpreted: %s", prompt)
	}
}
