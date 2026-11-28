package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"ori/internal/app"
	"ori/internal/bus"
	"ori/internal/llm"
	"ori/internal/llm/protocol"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/tool"
	"ori/internal/tools/fs"
)

func TestResponsesMixedItemsAndResume(t *testing.T) {
	const reasoning = `{"type":"reasoning","id":"rs","encrypted_content":"opaque","summary":[{"type":"summary_text","text":"look up both"}]}`
	const hosted = `{"type":"file_search_call","id":"fs","status":"completed","queries":["manual"],"results":[]}`
	const firstCall = `{"type":"function_call","id":"fc_A","call_id":"A","name":"read_file","arguments":"{\"path\":\"a.txt\"}","status":"completed"}`
	const secondCall = `{"type":"function_call","id":"fc_B","call_id":"B","name":"read_file","arguments":"{\"path\":\"b.txt\"}","status":"completed"}`
	const commentary = `{"type":"message","role":"assistant","phase":"commentary","id":"msg_c","status":"completed","content":[{"type":"output_text","text":"Checking.","annotations":[]}]}`
	const final = `{"type":"message","role":"assistant","phase":"final_answer","id":"msg_f","status":"completed","content":[{"type":"output_text","text":"Alpha and Bravo.","annotations":[{"type":"url_citation","url":"https://example.test/manual","title":"Manual","start_index":0,"end_index":5},{"type":"file_citation","file_id":"file-A","filename":"notes.pdf"}]}]}`
	const answer = "Alpha and Bravo.\n\nManual — https://example.test/manual\nnotes.pdf"
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("store_%t", stored), func(t *testing.T) {
			firstOutput := strings.Join([]string{reasoning, hosted, firstCall, secondCall}, ",")
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Input        []map[string]any
					Tools        []map[string]any
					Previous     string `json:"previous_response_id"`
					Store        bool
					Instructions string
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if body.Store != stored || body.Instructions != "test rules" {
					t.Errorf("incorrect store or instructions: %+v", body)
				}
				var toolTypes []string
				for _, d := range body.Tools {
					toolTypes = append(toolTypes, d["type"].(string))
				}
				if !slices.Equal(toolTypes, []string{"function", "web_search", "file_search"}) {
					t.Errorf("tool types: %v", toolTypes)
				}
				step := requests.Add(1)
				// Once on a later request the endpoint has evicted the stored parent.
				if stored && step == 3 {
					if body.Previous != "resp2" || len(body.Input) != 1 {
						t.Errorf("did not resume from disk: %+v", body)
					}
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"error":{"code":"previous_response_not_found"}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				send := func(event string) { fmt.Fprintf(w, "data: %s\n\n", event) }
				switch step {
				case 1:
					// Delivery order is deliberately different from output order.
					for _, x := range []struct {
						index int
						raw   string
					}{{3, secondCall}, {0, reasoning}, {2, firstCall}} {
						send(fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, x.index, x.raw))
					}
					send(`{"type":"response.file_search_call.searching","output_index":1,"item_id":"fs"}`)
					send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp1","output":[%s]}}`, firstOutput))
				case 2:
					rows := body.Input
					if stored {
						if body.Previous != "resp1" {
							t.Errorf("wrong parent: %q", body.Previous)
						}
					} else {
						if body.Previous != "" || len(rows) != 7 {
							t.Errorf("bad manual replay: %+v", body)
							return
						}
						checkReplay(t, rows[1:5], firstOutput)
						rows = rows[5:]
					}
					if len(rows) != 2 || rows[0]["type"] != "function_call_output" || rows[0]["call_id"] != "A" || !strings.Contains(fmt.Sprint(rows[0]["output"]), "Alpha") || rows[1]["call_id"] != "B" || !strings.Contains(fmt.Sprint(rows[1]["output"]), "Bravo") {
						t.Errorf("mismatched function results: %+v", rows)
					}
					send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp2","output":[%s,%s]}}`, commentary, final))
				default:
					if body.Previous != "" || len(body.Input) != 10 {
						t.Errorf("wrong recovered history: %+v", body)
						return
					}
					checkReplay(t, body.Input[1:5], firstOutput)
					checkReplay(t, body.Input[7:9], commentary+","+final)
					send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp3","output":[%s]}}`, final))
				}
			}))
			defer server.Close()
			client, err := protocol.New(protocol.Responses, server.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			client = client.WithResponses(protocol.ResponsesOptions{Store: stored, WebSearch: true, VectorStoreIDs: []string{"vs"}})
			dir := t.TempDir()
			for path, text := range map[string]string{"a.txt": "Alpha", "b.txt": "Bravo"} {
				if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			reg := tool.NewRegistry()
			files, err := fs.OpenFilesystem(dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(files.Close)
			reg.Register(fs.NewReadFileTool(files))
			storeDir := t.TempDir()
			var local, remote []string
			for _, prompt := range []string{"read both", "repeat"} {
				store, err := session.NewFileSessionStore(storeDir)
				if err != nil {
					t.Fatal(err)
				}
				d := app.NewDispatcher(app.DispatcherOptions{
					Bus:          bus.New(4),
					SessionStore: store,
					ToolRegistry: reg,
					Settings: app.AgentSettings{
						StreamFn:         client.Stream,
						Model:            llm.Model{ID: "test", Provider: "test", API: protocol.Responses},
						SystemPrompt:     "test rules",
						TransformContext: runtime.RuntimeContextTransform(runtime.RuntimeContext{}),
					},
				})
				d.SubscribeRuntimeEvents(func(e runtime.Event) {
					if x, ok := e.ToolStart(); ok {
						local = append(local, x.ToolCallID)
					}
					if x, ok := e.MessageUpdate(); ok && x.StreamEvent.ProviderTool != nil {
						remote = append(remote, x.StreamEvent.ProviderTool.Status)
					}
				})
				out, err := d.ProcessDirect(t.Context(), prompt, "k", "cli", "test")
				if err != nil || out == nil || out.Content != answer {
					t.Fatalf("answer: %+v, %v", out, err)
				}
			}
			restored, err := session.NewFileSessionStore(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			views := app.NewManagementService(app.ManagementOptions{SessionStore: restored}).SessionMessages("k")
			for _, view := range views {
				if strings.Contains(view.Content, "Checking.") {
					t.Fatalf("restored commentary as answer: %q", view.Content)
				}
			}
			if views[len(views)-1].Content != answer {
				t.Fatalf("restored answer: %q", views[len(views)-1].Content)
			}
			if !slices.Equal(local, []string{"A", "B"}) || !slices.Equal(remote, []string{"searching", "completed"}) {
				t.Fatalf("local=%v remote=%v", local, remote)
			}
			want := int32(3)
			if stored {
				want++
			}
			if requests.Load() != want {
				t.Fatalf("requests: %d", requests.Load())
			}
		})
	}
}

func checkReplay(t *testing.T, rows []map[string]any, items string) {
	t.Helper()
	var expected []map[string]any
	if err := json.Unmarshal([]byte("["+items+"]"), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rows, expected) {
		t.Errorf("changed replay items:\ngot  %v\nwant %v", rows, expected)
	}
}
