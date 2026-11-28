package protocol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ori/internal/llm"
)

func TestResponsesContinuationHonorsEditsAndConnection(t *testing.T) {
	client, err := New(Responses, "https://example.test/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	client = client.WithResponses(ResponsesOptions{Store: true})
	model := llm.Model{API: Responses, Provider: "lab", ID: "test"}
	user := func(text string) llm.UserMessage {
		return llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: text}}}
	}
	first := user("original")
	s := newStream(t.Context(), make(chan llm.StreamEvent, 16), model)
	if _, err := client.responses.request(model, llm.Context{Messages: []llm.Message{first}}, llm.StreamOptions{}, s, replayOrigin(client.base, nil)); err != nil {
		t.Fatal(err)
	}
	done, err := s.responsesEvent([]byte(`{"type":"response.completed","response":{"id":"resp","output":[{"type":"reasoning","id":"rs","encrypted_content":"secret-reasoning","summary":[]},{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"answer"}]}]}}`))
	if !done || err != nil {
		t.Fatalf("terminal: %v, %v", done, err)
	}
	s.finish(nil)
	testCases := []struct {
		name                   string
		first                  string
		edit, other            bool
		wantParent, wantOpaque bool
	}{
		{"unchanged", "original", false, false, true, true},
		{"edited prefix", "changed", false, false, false, true},
		{"edited assistant", "original", true, false, false, false},
		{"other endpoint", "original", false, true, false, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := *client
			if tc.other {
				c.base = "https://other.test/v1"
			}
			m := s.message
			if tc.edit {
				m.Content = []llm.Content{llm.TextContent{Text: "replacement"}}
			}
			state := newStream(t.Context(), make(chan llm.StreamEvent, 4), model)
			body, err := c.responses.request(model, llm.Context{Messages: []llm.Message{user(tc.first), m, user("next")}}, llm.StreamOptions{}, state, replayOrigin(c.base, nil))
			if err != nil {
				t.Fatal(err)
			}
			_, parent := body["previous_response_id"]
			if parent != tc.wantParent {
				t.Errorf("parent = %v", body["previous_response_id"])
			}
			replayed := body["input"]
			if parent {
				replayed = state.responses.fullInput
			}
			data, _ := json.Marshal(replayed)
			if strings.Contains(string(data), "secret-reasoning") != tc.wantOpaque {
				t.Errorf("replayed %s", data)
			}
		})
	}
}

func TestIncompleteResponseNeverDispatchesPartialFunction(t *testing.T) {
	for _, reason := range []string{"max_output_tokens", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "data: "+`{"type":"response.incomplete","response":{"id":"partial","incomplete_details":{"reason":%q},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial text"}]},{"type":"function_call","call_id":"unfinished","name":"read","arguments":"{","status":"incomplete"}]}}`+"\n\n", reason)
			}))
			defer srv.Close()
			client, _ := New(Responses, srv.URL, "")
			var end llm.StreamEvent
			for ev := range client.Stream(t.Context(), llm.Model{ID: "test"}, llm.Context{}, llm.StreamOptions{}) {
				end = ev
			}
			m := end.Message
			if end.Kind != llm.StreamEventDone || m == nil || m.IncompleteReason != reason || plain(m.Content) != "partial text" || len(m.Content) != 1 || strings.Contains(string(m.ProviderState), "unfinished") {
				t.Fatalf("incorrect incomplete response: %+v", m)
			}
			if reason == "max_output_tokens" && m.StopReason != llm.StopReasonLength || reason == "content_filter" && m.StopReason != llm.StopReasonIncomplete {
				t.Fatalf("stop reason: %s", m.StopReason)
			}
		})
	}
}

func TestResponsesRejectsUnfinishedFunctionAndKeepsCommentary(t *testing.T) {
	client, err := New(Responses, "https://example.test/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	s := newStream(t.Context(), make(chan llm.StreamEvent, 16), llm.Model{API: Responses})
	if _, err := client.responses.request(llm.Model{}, llm.Context{}, llm.StreamOptions{}, s, replayOrigin(client.base, nil)); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","phase":"commentary"}}`,
		`{"type":"response.output_text.delta","output_index":0,"delta":"Working."}`,
		`{"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Working."}]},{"type":"function_call","call_id":"partial","name":"read","arguments":"{}","status":"in_progress"}]}}`,
	} {
		if _, err := s.responsesEvent([]byte(event)); err != nil {
			t.Fatal(err)
		}
	}
	s.finish(nil)
	if s.message.StopReason != llm.StopReasonError || len(s.message.Content) != 1 {
		t.Fatalf("unfinished function accepted: %+v", s.message)
	}
	if text, ok := s.message.Content[0].(llm.TextContent); !ok || text.Phase != "commentary" || text.Text != "Working." {
		t.Fatalf("lost commentary on error: %+v", s.message.Content)
	}
}

func TestLegacyReasoningWithoutEndpointIsNotReplayed(t *testing.T) {
	model := llm.Model{API: Responses, Provider: "lab", ID: "model"}
	client, err := New(Responses, "https://new.example.test/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	history := llm.AssistantMessage{API: model.API, Provider: model.Provider, Model: model.ID, StopReason: llm.StopReasonAborted,
		Content: []llm.Content{llm.ThinkingContent{Signature: `{"type":"reasoning","encrypted_content":"old-only"}`}, llm.TextContent{Text: "visible"}}}
	body, err := client.responses.request(model, llm.Context{Messages: []llm.Message{history}}, llm.StreamOptions{}, newStream(t.Context(), make(chan llm.StreamEvent, 1), model), replayOrigin(client.base, nil))
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(body["input"])
	if err != nil || strings.Contains(string(input), "old-only") || !strings.Contains(string(input), "visible") {
		t.Fatalf("input=%s err=%v", input, err)
	}
}

func TestGatewayAccountIsolationOnWire(t *testing.T) {
	for _, api := range []string{Chat, Responses} {
		t.Run(api, func(t *testing.T) {
			type captured struct {
				key, tenant string
				body        json.RawMessage
			}
			requests := make(chan captured, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				requests <- captured{r.Header.Get("Authorization"), r.Header.Get("X-Tenant"), body}
				w.Header().Set("Content-Type", "text/event-stream")
				if api == Responses {
					fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"parent-a","output":[{"type":"reasoning","encrypted_content":"opaque-a"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"visible answer"}]}]}}`+"\n\n")
				} else {
					fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"reasoning_content":"opaque-a","content":"visible answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
				}
			}))
			defer srv.Close()
			client, err := New(api, srv.URL, "a")
			if err != nil {
				t.Fatal(err)
			}
			client = client.WithResponses(ResponsesOptions{Store: true, WebSearch: true, VectorStoreIDs: []string{"vs-a"}})
			model := llm.Model{ID: "m", Provider: "lab", API: api}
			history := llm.Context{Messages: []llm.Message{llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: "hello"}}}}}
			run := func(t *testing.T, opts llm.StreamOptions) (llm.AssistantMessage, captured) {
				t.Helper()
				var answer *llm.AssistantMessage
				for event := range client.Stream(t.Context(), model, history, opts) {
					if event.Kind == llm.StreamEventError {
						t.Fatal(event.ErrorMessage)
					}
					if event.Kind == llm.StreamEventDone {
						answer = event.Message
					}
				}
				if answer == nil {
					t.Fatal("missing terminal message")
				}
				return *answer, <-requests
			}
			first, _ := run(t, llm.StreamOptions{})
			history.Messages = append(history.Messages, first, llm.UserMessage{Content: []llm.Content{llm.TextContent{Text: "continue"}}})
			for _, tc := range []struct {
				name, key, tenant string
				opts              llm.StreamOptions
				same              bool
			}{
				{"same credential", "Bearer a", "", llm.StreamOptions{APIKey: "a"}, true},
				{"changed key", "Bearer b", "", llm.StreamOptions{APIKey: "b"}, false},
				{"overridden authorization", "Bearer c", "", llm.StreamOptions{ExtraHeaders: map[string]string{"authorization": "Bearer c"}}, false},
				{"changed tenant", "Bearer a", "second", llm.StreamOptions{ExtraHeaders: map[string]string{"X-Tenant": "second"}}, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					_, req := run(t, tc.opts)
					if req.key != tc.key || req.tenant != tc.tenant {
						t.Fatal("unexpected account on request")
					}
					raw := string(req.body)
					if api == Chat {
						if strings.Contains(raw, "opaque-a") != tc.same || !strings.Contains(raw, "visible answer") {
							t.Fatal("incorrect chat reasoning replay")
						}
						return
					}
					for _, marker := range []string{"parent-a", "vs-a", "web_search", `"store":true`} {
						if strings.Contains(raw, marker) != tc.same {
							t.Fatalf("unexpected presence of %s", marker)
						}
					}
					if !tc.same && (strings.Contains(raw, "opaque-a") || !strings.Contains(raw, "visible answer")) {
						t.Fatal("cross-account Responses history was not portable")
					}
				})
			}
		})
	}
}
