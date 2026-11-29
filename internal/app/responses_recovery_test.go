package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/bus"
	"ori/internal/llm"
	"ori/internal/llm/protocol"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/tool"
)

// Model the disk state after one result of a two-call batch was persisted.
// Neither call should be dispatched again when a new user turn arrives.
func TestRecoverInterruptedResponsesSession(t *testing.T) {
	const output = `[{"type":"reasoning","id":"reason","summary":[],"encrypted_content":"opaque"},{"type":"function_call","call_id":"a","name":"action","arguments":"{}"},{"type":"function_call","call_id":"b","name":"action","arguments":"{}"}]`
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("store_%t", stored), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Input    []map[string]any
					Previous string `json:"previous_response_id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if requests.Add(1) == 1 {
					if !strings.Contains(fmt.Sprint(body.Input), "2025-02-03 10:00") {
						t.Errorf("missing original turn time: %v", body.Input)
					}
					fmt.Fprintf(w, "data: "+`{"type":"response.completed","response":{"id":"r1","output":%s}}`+"\n\n", output)
					return
				}
				rows := body.Input
				if stored {
					if body.Previous != "r1" {
						t.Errorf("lost stored continuation after restart: %q", body.Previous)
					}
				} else {
					if len(rows) != 7 {
						t.Errorf("bad full replay: %v", rows)
						return
					}
					if rows[1]["encrypted_content"] != "opaque" || rows[2]["call_id"] != "a" || rows[3]["call_id"] != "b" {
						t.Errorf("lost original items %v", rows[1:4])
					}
					rows = rows[4:]
				}
				if len(rows) != 3 || rows[0]["type"] != "function_call_output" || rows[0]["call_id"] != "a" || rows[0]["output"] != "already done" || rows[1]["type"] != "function_call_output" || rows[1]["call_id"] != "b" || !strings.Contains(fmt.Sprint(rows[1]["output"]), "unknown") || rows[2]["role"] != "user" {
					t.Errorf("incorrect tool recovery: %v", rows)
				}
				fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r2","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"resumed"}]}]}}`+"\n\n")
			}))
			defer server.Close()
			client, err := protocol.New(protocol.Responses, server.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			client = client.WithResponses(protocol.ResponsesOptions{Store: stored})
			model := llm.Model{API: protocol.Responses, Provider: "test", ID: "m"}
			dir := t.TempDir()
			store, err := session.NewFileSessionStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			sess, err := store.GetOrCreate("test")
			if err != nil {
				t.Fatal(err)
			}
			sess.Messages = []session.Message{{Role: "user", Content: session.Text("run"), Timestamp: time.Date(2025, 2, 3, 10, 0, 0, 0, time.FixedZone("test", 8*3600))}}
			if err := store.Save(sess); err != nil {
				t.Fatal(err)
			}
			transform := runtime.RuntimeContextTransform(runtime.RuntimeContext{})
			history, err := transform(t.Context(), messagesFromSession(sess))
			if err != nil {
				t.Fatal(err)
			}
			input, err := runtime.DefaultConvertToLLM(history)
			if err != nil {
				t.Fatal(err)
			}
			var last llm.StreamEvent
			for ev := range client.Stream(t.Context(), model, llm.Context{Messages: input}, llm.StreamOptions{}) {
				last = ev
			}
			if last.StopReason != llm.StopReasonToolUse {
				t.Fatalf("first response: %+v", last)
			}
			persister := newTranscriptPersister(sess.Key, store)
			persister.append(session.FromAssistant(*last.Message))
			persister.append(session.FromToolResult(llm.ToolResultMessage{ToolCallID: "a", ToolName: "action", Content: []llm.Content{llm.TextContent{Text: "already done"}}}))
			// Prior session writers omitted {}. Exercise that representation too.
			paths, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("session files: %v, %v", paths, err)
			}
			path := paths[0]
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			legacy := strings.ReplaceAll(string(data), `,"arguments":{}`, "")
			if legacy == string(data) {
				t.Fatal("fixture has no empty arguments")
			}
			if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
				t.Fatal(err)
			}

			reopened, err := session.NewFileSessionStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			d := NewDispatcher(DispatcherOptions{
				Bus:          bus.New(4),
				SessionStore: reopened,
				ToolRegistry: tool.NewRegistry(),
				Settings: AgentSettings{
					StreamFn:         client.Stream,
					Model:            model,
					TransformContext: transform,
				},
			})
			d.SubscribeRuntimeEvents(func(e runtime.Event) {
				if _, ok := e.ToolStart(); ok {
					t.Error("redispatched interrupted batch")
				}
			})
			out, err := d.ProcessDirect(t.Context(), "continue", "test", "cli", "test")
			if err != nil || out == nil || out.Content != "resumed" || requests.Load() != 2 {
				t.Fatalf("recovery: %+v, %v, requests=%d", out, err, requests.Load())
			}
		})
	}
}

func TestFailedResponsesTurnAfterEndpointChange(t *testing.T) {
	const opaque = "old-endpoint-only"
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: "+`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","encrypted_content":"old-endpoint-only","summary":[]}}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"type":"response.output_text.delta","output_index":1,"delta":"partial answer"}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"type":"response.failed","response":{"error":{"message":"interrupted"}}}`+"\n\n")
	}))
	defer oldServer.Close()
	newServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input    json.RawMessage
			Previous string `json:"previous_response_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		input := string(body.Input)
		if body.Previous != "" || strings.Contains(input, opaque) || !strings.Contains(input, "partial answer") || !strings.Contains(input, "resume") {
			t.Errorf("unexpected recovery request: %s", input)
		}
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`+"\n\n")
	}))
	defer newServer.Close()
	dir := t.TempDir()
	open := func(base string) *Dispatcher {
		t.Helper()
		store, err := session.NewFileSessionStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		client, err := protocol.New(protocol.Responses, base, "")
		if err != nil {
			t.Fatal(err)
		}
		return NewDispatcher(DispatcherOptions{
			SessionStore: store,
			ToolRegistry: tool.NewRegistry(),
			Settings: AgentSettings{
				Model:    llm.Model{API: protocol.Responses, Provider: "lab", ID: "test"},
				StreamFn: client.Stream,
			},
		})
	}
	if _, err := open(oldServer.URL).ProcessDirect(t.Context(), "first", "key", "cli", "key"); err == nil {
		t.Fatal("expected failed stream")
	}
	reply, err := open(newServer.URL).ProcessDirect(t.Context(), "resume", "key", "cli", "key")
	if err != nil || reply == nil || reply.Content != "ok" {
		t.Fatalf("reply=%v error=%v", reply, err)
	}
}

func TestAssistantContentStorageRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name    string
		parts   []llm.Content
		state   json.RawMessage
		compact bool
	}{
		{"plain text", []llm.Content{llm.TextContent{Text: "hello"}}, nil, true},
		{"Responses text blocks", []llm.Content{llm.TextContent{Text: "one"}, llm.TextContent{Text: "two", Phase: "final_answer", Citations: []llm.Citation{{FileID: "file", Filename: "notes"}}}}, json.RawMessage(`{"origin":"test"}`), false},
		{"interleaved call", []llm.Content{llm.TextContent{Text: "first"}, llm.ToolCallContent{ID: "id", Name: "lookup", Arguments: map[string]any{}}, llm.TextContent{Text: "last"}}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := session.NewFileSessionStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			sess, err := store.GetOrCreate("key")
			if err != nil {
				t.Fatal(err)
			}
			newTranscriptPersister(sess.Key, store).append(session.FromAssistant(llm.AssistantMessage{Content: tc.parts, ProviderState: tc.state}))
			reopened, err := session.NewFileSessionStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := reopened.GetOrCreate("key")
			if err != nil {
				t.Fatal(err)
			}
			if len(saved.Messages) != 1 {
				t.Fatalf("saved %d rows", len(saved.Messages))
			}
			wire, err := json.Marshal(saved.Messages[0].Content)
			if err != nil {
				t.Fatal(err)
			}
			compact := len(wire) > 0 && wire[0] == '"'
			m, _ := runtime.Unwrap(messagesFromSession(saved)[0])
			assistant := m.(llm.AssistantMessage)
			if compact != tc.compact || !reflect.DeepEqual(assistant.Content, tc.parts) || !bytes.Equal(assistant.ProviderState, tc.state) {
				t.Fatalf("compact=%v, restored=%+v", compact, assistant)
			}
		})
	}
}

func TestAnthropicResumeAfterEndpointOrAccountChange(t *testing.T) {
	server := func(originalServer bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wantOpaque := originalServer && r.Header.Get("x-api-key") == "account-a"
			var body struct{ Messages []json.RawMessage }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			if len(body.Messages) > 1 {
				history := string(body.Messages[1])
				for _, marker := range []string{"signed-by-first", "opaque-redacted", "private-thinking"} {
					if strings.Contains(history, marker) != wantOpaque {
						t.Errorf("wrong replay of %q at %s", marker, r.Host)
					}
				}
				if !strings.Contains(history, "visible answer") {
					t.Error("lost portable answer")
				}
			} else if !wantOpaque {
				t.Error("no restored history for new endpoint")
			}
			for _, event := range []string{
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"private-thinking","signature":"signed-by-first"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque-redacted"}}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"visible answer"}}`,
				`{"type":"content_block_stop","index":2}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`,
			} {
				fmt.Fprintf(w, "data: %s\n\n", event)
			}
		}))
	}
	first := server(true)
	defer first.Close()
	second := server(false)
	defer second.Close()
	dir := t.TempDir()
	for _, target := range []struct{ base, key string }{
		{first.URL, "account-a"}, {first.URL, "account-a"}, {first.URL, "account-b"}, {second.URL, "account-a"},
	} {
		store, err := session.NewFileSessionStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		client, err := protocol.New(protocol.Anthropic, target.base, target.key)
		if err != nil {
			t.Fatal(err)
		}
		d := NewDispatcher(DispatcherOptions{
			SessionStore: store,
			ToolRegistry: tool.NewRegistry(),
			Settings: AgentSettings{
				Model:    llm.Model{API: protocol.Anthropic, Provider: "same-connection", ID: "same-model"},
				StreamFn: client.Stream,
			},
		})
		reply, err := d.ProcessDirect(t.Context(), "continue", "key", "cli", "key")
		if err != nil || reply == nil || reply.Content != "visible answer" {
			t.Fatalf("reply=%v error=%v", reply, err)
		}
	}
}
