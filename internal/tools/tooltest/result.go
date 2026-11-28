package tooltest

import (
	"testing"

	"ori/internal/llm"
	"ori/internal/tool"
)

// SingleText verifies the result contains exactly one text block.
func SingleText(t *testing.T, result *tool.Result) string {
	t.Helper()
	if result == nil || len(result.Content) != 1 {
		t.Fatalf("expected one content block, got %+v", result)
	}
	block, ok := result.Content[0].(llm.TextContent)
	if !ok {
		t.Fatalf("expected text, got %T", result.Content[0])
	}
	return block.Text
}
