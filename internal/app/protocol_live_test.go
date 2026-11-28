package app_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ori/internal/app"
	"ori/internal/bus"
	"ori/internal/llm"
	"ori/internal/llm/protocol"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/tool"
	"ori/internal/tools/fs"
)

// TestLiveProtocolSession is opt-in. Only a synthetic fixture and a read tool
// restricted to its temporary directory are exposed to the chosen endpoint.
func TestLiveProtocolSession(t *testing.T) {
	base, model := os.Getenv("ORI_TEST_API_BASE"), os.Getenv("ORI_TEST_MODEL")
	if base == "" || model == "" {
		t.Skip("set ORI_TEST_API_BASE and ORI_TEST_MODEL for a live endpoint")
	}
	for _, api := range []string{protocol.Chat, protocol.Responses, protocol.Anthropic} {
		t.Run(api, func(t *testing.T) {
			client, err := protocol.New(api, base, os.Getenv("ORI_TEST_API_KEY"))
			if err != nil {
				t.Fatal(err)
			}
			runFileConversation(t, client, llm.Model{Provider: "test", API: api, ID: model}, []byte("cedar-7402"))
		})
	}
}

func runFileConversation(t *testing.T, client llm.Provider, model llm.Model, fileContents []byte) {
	t.Helper()
	workspace := t.TempDir()
	const token = "cedar-7402"
	if err := os.WriteFile(filepath.Join(workspace, "fixture.txt"), fileContents, 0600); err != nil {
		t.Fatal(err)
	}
	storeDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for i, prompt := range []string{"Call read_file on fixture.txt, then reply with the exact contents.", "Repeat the value from the previous turn without using any tools."} {
		store, err := session.NewFileSessionStore(storeDir)
		if err != nil {
			t.Fatal(err)
		}
		reg := tool.NewRegistry()
		files, err := fs.OpenFilesystem(workspace, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(files.Close)
		reg.Register(fs.NewReadFileTool(files))
		d := app.NewDispatcher(app.DispatcherOptions{
			Bus:          bus.New(10),
			ToolRegistry: reg,
			SessionStore: store,
			Settings: app.AgentSettings{
				Model:            model,
				StreamFn:         client.Stream,
				TransformContext: runtime.RuntimeContextTransform(runtime.RuntimeContext{}),
				SystemPrompt:     "Follow the user's request. Use only the provided read tool for the test fixture.",
			},
		})
		result, err := d.ProcessDirect(ctx, prompt, "cli:protocol", "cli", "protocol")
		if err != nil {
			t.Fatal(err)
		}
		if result == nil || !strings.Contains(result.Content, token) {
			t.Fatalf("turn %d: expected fixture value, got %+v", i+1, result)
		}
		calls, results := 0, 0
		var id string
		sess, err := store.GetOrCreate("cli:protocol")
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range sess.Messages {
			for _, call := range m.ToolCalls {
				calls++
				id = call.ID
				if call.Name != "read_file" || call.Arguments["path"] != "fixture.txt" {
					t.Fatalf("unexpected call %+v", call)
				}
			}
			if m.Role == "tool" {
				results++
				if id == "" || id != m.ToolCallID {
					t.Fatalf("tool result %q does not match %q", m.ToolCallID, id)
				}
			}
		}
		if calls != 1 || results != 1 {
			t.Fatalf("turn %d: %d calls, %d results", i+1, calls, results)
		}
	}
}
