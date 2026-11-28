package fs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ori/internal/llm"
)

func TestFilesystemRoots(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "work")
	other := filepath.Join(parent, "work-other")
	for _, dir := range []string{workspace, other} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	files, err := OpenFilesystem(workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(files.Close)
	writer := NewWriteFileTool(files)
	write := func(path string) error {
		_, err := writer.Execute(t.Context(), "call", map[string]any{"path": path, "content": "fixture"}, nil)
		return err
	}
	if err := write("nested/input.txt"); err != nil {
		t.Fatal(err)
	}
	if err := write(filepath.Join(other, "outside")); err == nil {
		t.Fatal("accepted a sibling directory")
	}
	if err := os.Symlink(other, filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	if err := write("link/new/file"); err == nil {
		t.Fatal("followed a link outside the configured root")
	}
	if err := os.Symlink("nested", filepath.Join(workspace, "local")); err != nil {
		t.Fatal(err)
	}
	out, err := NewReadFileTool(files).Execute(t.Context(), "call", map[string]any{"path": "local/input.txt"}, nil)
	if err != nil || !strings.Contains(out.Content[0].(llm.TextContent).Text, "fixture") {
		t.Fatalf("read within workspace: %v, %v", out, err)
	}
	out, err = NewFindTool(files).Execute(t.Context(), "call", map[string]any{"path": ".", "pattern": "fixture"}, nil)
	if err != nil || !strings.Contains(out.Content[0].(llm.TextContent).Text, "input.txt") {
		t.Fatalf("search workspace: %v, %v", out, err)
	}
	if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
		t.Fatalf("sibling changed: %v, %v", entries, err)
	}

	files2, err := OpenFilesystem(workspace, []string{other, "nested"})
	if err != nil {
		t.Fatal(err)
	}
	defer files2.Close()
	for _, path := range []string{filepath.Join(other, "output"), "nested/output"} {
		if _, err := NewWriteFileTool(files2).Execute(t.Context(), "call", map[string]any{"path": path, "content": "ok"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewWriteFileTool(files2).Execute(t.Context(), "call", map[string]any{"path": "outside.txt", "content": "x"}, nil); err == nil {
		t.Fatal("explicit roots should replace the default")
	}
}
