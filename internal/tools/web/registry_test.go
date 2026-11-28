package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ori/internal/tools/tooltest"
)

func TestWebFetchResult(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("local fixture"))
	}))
	defer server.Close()
	result, err := NewWebTool().fetchDirect(t.Context(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct{ Text, URL, Extractor string }
	if err := json.Unmarshal([]byte(tooltest.SingleText(t, result)), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.URL != server.URL || payload.Extractor != "raw" || !strings.HasPrefix(payload.Text, "[External content") || !strings.Contains(payload.Text, "local fixture") {
		t.Fatalf("unexpected page %+v", payload)
	}
	details, ok := result.Details.(map[string]any)
	if !ok || details["text"] != payload.Text {
		t.Fatalf("unexpected details %+v", result.Details)
	}
}
