package fs

import (
	"strings"
	"testing"

	"ori/internal/tool"
	"ori/internal/tools/tooltest"
)

func TestFileToolsThroughRegistry(t *testing.T) {
	files, err := OpenFilesystem(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(files.Close)
	reg := tool.NewRegistry()
	for _, fileTool := range []tool.AgentTool{NewWriteFileTool(files), NewEditFileTool(files), NewReadFileTool(files), NewListDirTool(files), NewGlobTool(files), NewFindTool(files)} {
		reg.Register(fileTool)
	}
	for _, step := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"write_file", map[string]any{"path": "fixture.txt", "content": "one\ntwo"}, "wrote 7 bytes"},
		{"edit_file", map[string]any{"path": "fixture.txt", "old_text": "two", "new_text": "three"}, "edited fixture.txt"},
		{"read_file", map[string]any{"path": "fixture.txt", "offset": float64(2), "limit": 1}, "2| three"},
		{"list_dir", map[string]any{"path": "."}, "fixture.txt"},
		{"find", map[string]any{"path": ".", "pattern": "*.txt"}, "fixture.txt"},
		{"grep", map[string]any{"path": ".", "pattern": "three"}, "fixture.txt"},
	} {
		result, err := reg.Execute(t.Context(), step.name, "call", step.args, nil)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := tooltest.SingleText(t, result); !strings.Contains(got, step.want) {
			t.Fatalf("%s returned %q, want %q", step.name, got, step.want)
		}
	}
}
