package app_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"ori/internal/app"
	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/llm/protocol"
	"ori/internal/session"
	"ori/internal/tool"
)

// These direct HTTP endpoints enforce the wire shape for a call, tool-result
// continuation and restored session. No upstream account is needed in CI.
func TestConfiguredProtocolSession(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="
	image, err := base64.StdEncoding.DecodeString(png)
	if err != nil {
		t.Fatal(err)
	}
	for _, api := range []string{protocol.Chat, protocol.Responses, protocol.Anthropic} {
		for _, fixture := range []struct {
			name            string
			data            []byte
			expectedContent string
		}{
			{"text", []byte("cedar-7402"), "cedar-7402"},
			{"image", image, map[string]string{
				protocol.Chat:      `"image_url":{"url":"data:image/png;base64,` + png + `"}`,
				protocol.Responses: `"image_url":"data:image/png;base64,` + png + `","type":"input_image"`,
				protocol.Anthropic: `"source":{"data":"` + png + `","media_type":"image/png","type":"base64"}`,
			}[api]},
		} {
			t.Run(api+"/"+fixture.name, func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					step := requests.Add(1)
					paths := map[string]string{"chat": "/chat/completions", "responses": "/responses", "anthropic": "/messages"}
					if r.URL.Path != "/api/v1"+paths[api] {
						t.Errorf("unexpected path %q", r.URL.Path)
					}
					if api == protocol.Anthropic {
						if r.Header.Get("x-api-key") != "secret" || r.Header.Get("anthropic-version") == "" {
							t.Error("missing Messages credentials or version")
						}
					} else if r.Header.Get("Authorization") != "Bearer secret" {
						t.Error("missing bearer credentials")
					}
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					if body["stream"] != true || body["model"] != "fixture-model" {
						t.Error("wrong stream or model")
					}
					if err := checkConversationRequest(api, int(step), body, fixture.expectedContent); err != nil {
						t.Error(err)
						http.Error(w, err.Error(), 400)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					for _, data := range fixtureEvents(api, step == 1) {
						fmt.Fprintf(w, "data: %s\n\n", data)
						w.(http.Flusher).Flush()
					}
				}))
				defer server.Close()
				dir := t.TempDir()
				path := filepath.Join(dir, "config.json")
				// Exercise the same Viper load, stock wiring and model resolution as the CLI.
				cfgJSON := fmt.Sprintf(`{"agents":{"workspace":%q,"provider":"lab","model":"fixture-model","api":%q},"providers":{"connections":{"lab":{"api":"chat","responses_web_search":true,"api_key":"secret","api_base":%q}}}}`, dir, api, server.URL+"/api/v1/")
				if err := os.WriteFile(path, []byte(cfgJSON), 0600); err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Load(path)
				if err != nil {
					t.Fatal(err)
				}
				a, err := app.New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer a.Stop()
				p, err := a.LLMRegistry.Get("lab")
				if err != nil {
					t.Fatal(err)
				}
				model := a.Dispatcher.Model()
				if model.API != api || model.Provider != "lab" {
					t.Fatalf("unexpected model %+v", model)
				}
				runFileConversation(t, p, model, fixture.data)
				if requests.Load() != 3 {
					t.Errorf("got %d requests, want three", requests.Load())
				}
			})
		}
	}
}

func checkConversationRequest(api string, step int, body map[string]any, expectedContent string) error {
	raw, _ := json.Marshal(body)
	// These markers are protocol-specific field names and IDs. The scripted
	// server rejects a tool result encoded with another protocol's vocabulary.
	expected := []string{`"read_file"`, "Use only the provided read tool"}
	switch api {
	case protocol.Chat:
		expected = append(expected, `"role":"system"`, `"function":{`)
		if step > 1 {
			expected = append(expected, `"tool_call_id":"call_42"`, `"tool_calls":[`, `"role":"tool"`)
		}
	case protocol.Responses:
		expected = append(expected, `"instructions":`, `"input":[`, `"type":"function"`, `"type":"web_search"`)
		if step > 1 {
			expected = append(expected, `"call_id":"call_42"`, `"type":"function_call_output"`, `"encrypted_content":"opaque"`)
		}
	case protocol.Anthropic:
		expected = append(expected, `"system":`, `"input_schema":`)
		if step > 1 {
			expected = append(expected, `"tool_use_id":"call_42"`, `"type":"tool_result"`, `"signature":"signed"`)
		}
	}
	if step > 1 {
		expected = append(expected, expectedContent)
	}
	if step == 3 {
		expected = append(expected, "previous turn")
	}
	for _, want := range expected {
		if !strings.Contains(string(raw), want) {
			return fmt.Errorf("%s turn %d missing %s in %s", api, step, want, raw)
		}
	}
	return nil
}

func fixtureEvents(api string, tool bool) []string {
	switch api {
	case protocol.Chat:
		if tool {
			return []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_42","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"fixture.txt\"}"}}]},"finish_reason":"tool_calls"}]}`, "[DONE]"}
		}
		return []string{`{"choices":[{"delta":{"content":"cedar-"}}]}`, `{"choices":[{"delta":{"content":"7402"},"finish_reason":"stop"}]}`, "[DONE]"}
	case protocol.Responses:
		if tool {
			return []string{
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_42","name":"read_file","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"path\":"}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"\"fixture.txt\"}"}`,
				`{"type":"response.completed","response":{"id":"resp_1"}}`}
		}
		return []string{`{"type":"response.output_text.delta","delta":"cedar-"}`, `{"type":"response.output_text.delta","delta":"7402"}`, `{"type":"response.completed","response":{"id":"resp_2"}}`}
	default:
		events := []string{`{"type":"message_start","message":{"id":"msg_1"}}`}
		if tool {
			return append(events,
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"read fixture"}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"signed"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_42","name":"read_file","input":{}}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"fixture.txt\"}"}}`,
				`{"type":"content_block_stop","index":1}`, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`)
		}
		return append(events, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cedar-7402"}}`, `{"type":"content_block_stop","index":0}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`)
	}
}

type lookupIDTool struct{}

func (lookupIDTool) Name() string        { return "lookup" }
func (lookupIDTool) Description() string { return "Look up a numeric ID." }
func (lookupIDTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}}
}
func (lookupIDTool) Label() string                                               { return "Lookup" }
func (lookupIDTool) ExecutionMode() tool.ExecutionMode                           { return tool.ExecutionDefault }
func (lookupIDTool) PrepareArguments(raw map[string]any) (map[string]any, error) { return raw, nil }
func (lookupIDTool) Execute(_ context.Context, _ string, args map[string]any, _ tool.UpdateFn) (*tool.Result, error) {
	return &tool.Result{Content: []llm.Content{llm.TextContent{Text: fmt.Sprint(args["id"])}}}, nil
}

func TestToolIDSurvivesExecutionAndSessionReload(t *testing.T) {
	const args = `{"id":9007199254740993}`
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role      string
				Content   string
				ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if count.Add(1) == 1 {
			fmt.Fprintf(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","function":{"name":"lookup","arguments":%q}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", args)
			return
		}
		if len(req.Messages) < 3 || len(req.Messages[1].ToolCalls) != 1 || req.Messages[1].ToolCalls[0].Function.Arguments != args || req.Messages[2].Role != "tool" || req.Messages[2].Content != "9007199254740993" {
			t.Errorf("tool execution or replay changed ID: %+v", req.Messages)
		}
		fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := protocol.New(protocol.Chat, server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	reg := tool.NewRegistry()
	reg.Register(lookupIDTool{})
	for _, prompt := range []string{"lookup", "resume"} {
		store, err := session.NewFileSessionStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		d := app.NewDispatcher(app.DispatcherOptions{
			SessionStore: store,
			ToolRegistry: reg,
			Settings: app.AgentSettings{
				Model:    llm.Model{ID: "test", API: protocol.Chat},
				StreamFn: client.Stream,
			},
		})
		reply, err := d.ProcessDirect(t.Context(), prompt, "key", "cli", "test")
		if err != nil || reply == nil || reply.Content != "ok" {
			t.Fatalf("reply=%v error=%v", reply, err)
		}
	}
	if count.Load() != 3 {
		t.Fatalf("got %d model calls", count.Load())
	}
}
