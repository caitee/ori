package fs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ori/internal/tool"
	"ori/internal/tool/tooltest"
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
		{"read_file", map[string]any{"path": "fixture.txt", "limit": 1}, "offset=2"},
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

func TestFileToolFailuresReachRuntimeAsErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample"), []byte("repeat\nrepeat"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "binary"), []byte{0xff, 0xfe}, 0600); err != nil {
		t.Fatal(err)
	}
	files, err := OpenFilesystem(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(files.Close)
	reg := tool.NewRegistry()
	for _, fileTool := range []tool.AgentTool{NewReadFileTool(files), NewListDirTool(files), NewEditFileTool(files), NewGlobTool(files), NewFindTool(files)} {
		reg.Register(fileTool)
	}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		missing    bool
	}{
		{"read missing", "read_file", map[string]any{"path": "missing"}, true},
		{"read directory", "read_file", map[string]any{"path": "."}, false},
		{"read binary", "read_file", map[string]any{"path": "binary"}, false},
		{"read past end", "read_file", map[string]any{"path": "sample", "offset": 50}, false},
		{"list missing", "list_dir", map[string]any{"path": "missing"}, true},
		{"list file", "list_dir", map[string]any{"path": "sample"}, false},
		{"edit missing", "edit_file", map[string]any{"path": "missing", "old_text": "old", "new_text": "new"}, true},
		{"edit no match", "edit_file", map[string]any{"path": "sample", "old_text": "absent", "new_text": "new"}, false},
		{"edit ambiguous", "edit_file", map[string]any{"path": "sample", "old_text": "repeat", "new_text": "new"}, false},
		{"find missing", "find", map[string]any{"path": "missing", "pattern": "*"}, true},
		{"grep missing", "grep", map[string]any{"path": "missing", "pattern": "repeat"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := reg.Execute(t.Context(), tc.tool, "call", tc.args, nil)
			if err == nil || result != nil {
				t.Fatalf("expected tool failure, got result=%v err=%v", result, err)
			}
			if tc.missing && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing path cause lost: %v", err)
			}
		})
	}
}
