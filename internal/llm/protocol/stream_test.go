package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	orierrors "ori/internal/errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"ori/internal/llm"
)

func TestStreamErrors(t *testing.T) {
	for _, tt := range []struct {
		name, api  string
		status     int
		body, want string
	}{
		{"auth", Responses, 401, `{"error":{"message":"expired"}}`, "401"},
		{"chat disconnect", Chat, 200, "data: " + `{"choices":[{"delta":{"content":"partial"}}]}` + "\n\n", "unexpected EOF"},
		{"chat invalid arguments", Chat, 200, "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"read","arguments":"{"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n", "invalid JSON"},
		{"responses failure", Responses, 200, "data: " + `{"type":"response.failed","response":{"error":{"message":"failed upstream"}}}` + "\n\n", "failed upstream"},
		{"messages failure", Anthropic, 200, "data: " + `{"type":"error","error":{"message":"overloaded"}}` + "\n\n", "overloaded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tt.status); io.WriteString(w, tt.body) }))
			defer srv.Close()
			c, err := New(tt.api, srv.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			var terminal llm.StreamEvent
			count := 0
			for e := range c.Stream(t.Context(), llm.Model{ID: "m"}, llm.Context{}, llm.StreamOptions{}) {
				if e.Kind == llm.StreamEventError || e.Kind == llm.StreamEventDone {
					count++
					terminal = e
				}
			}
			if count != 1 || terminal.Kind != llm.StreamEventError || !strings.Contains(terminal.ErrorMessage, tt.want) {
				t.Fatalf("terminal %+v (%d)", terminal, count)
			}
			for _, part := range terminal.Message.Content {
				if _, ok := part.(llm.ToolCallContent); ok {
					t.Fatal("failed generation retained executable tool call")
				}
			}
		})
	}
}

func TestIncrementalStreamAndCancellation(t *testing.T) {
	disconnected := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(disconnected)
		fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"first"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c, _ := New(Chat, srv.URL, "")
	var got []llm.StreamEventKind
	var terminal llm.StreamEvent
	for e := range c.Stream(ctx, llm.Model{ID: "m"}, llm.Context{}, llm.StreamOptions{}) {
		got = append(got, e.Kind)
		if e.Kind == llm.StreamEventTextDelta {
			if e.Delta != "first" {
				t.Fatalf("delta = %q", e.Delta)
			}
			cancel()
		}
		terminal = e
	}
	want := []llm.StreamEventKind{llm.StreamEventStart, llm.StreamEventTextStart, llm.StreamEventTextDelta, llm.StreamEventError}
	if !reflect.DeepEqual(got, want) || terminal.StopReason != llm.StopReasonAborted {
		t.Fatalf("events %v, reason %s", got, terminal.StopReason)
	}
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("upstream request still running")
	}
}

func TestInterleavedChatToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, d := range []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"one","function":{"name":"lookup","arguments":"{\"k\":"}},{"index":1,"id":"two","function":{"name":"lookup","arguments":"{\"k\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}},{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":3}}`,
			"[DONE]",
		} {
			fmt.Fprintf(w, "data: %s\r\n\r\n", d)
		}
	}))
	defer srv.Close()
	c, _ := New(Chat, srv.URL, "")
	var events []llm.StreamEvent
	for e := range c.Stream(t.Context(), llm.Model{ID: "m"}, llm.Context{}, llm.StreamOptions{}) {
		events = append(events, e)
	}
	last := events[len(events)-1]
	if last.Kind != llm.StreamEventDone || last.StopReason != llm.StopReasonToolUse || last.Message.Usage.Input != 9 || len(last.Message.Content) != 2 {
		t.Fatalf("terminal %+v", last)
	}
	for i, want := range []string{"one", "two"} {
		call := last.Message.Content[i].(llm.ToolCallContent)
		if call.ID != want || call.Arguments["k"] != json.Number(strconv.Itoa(i+1)) {
			t.Fatalf("call %d = %+v", i, call)
		}
	}
	if len(events[0].Partial.Content) != 0 || events[1].Partial.Content[0].(llm.ToolCallContent).Arguments != nil {
		t.Fatal("earlier event mutated")
	}
}

func TestNewRejectsInvalidEndpoint(t *testing.T) {
	for _, tt := range []struct{ api, base string }{{"unknown", "https://host/v1"}, {Chat, ""}, {Chat, "file:///tmp"}, {Chat, "https://user:password@host/v1"}} {
		if _, err := New(tt.api, tt.base, ""); err == nil {
			t.Errorf("accepted %q %q", tt.api, tt.base)
		}
	}
}

func TestChatStopWithFunctionCall(t *testing.T) {
	s := newStream(t.Context(), make(chan llm.StreamEvent, 16), llm.Model{API: Chat})
	_, err := s.chatEvent([]byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","function":{"name":"read","arguments":"{}"}}]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.chatEvent([]byte(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s.finish(nil)
	if s.message.StopReason != llm.StopReasonToolUse || len(s.message.Content) != 1 || s.message.Content[0].(llm.ToolCallContent).ID != "call" {
		t.Fatalf("lost tool call: %+v", s.message)
	}
}

func TestStreamInactivityTimeout(t *testing.T) {
	const idle = 150 * time.Millisecond
	for _, phase := range []string{"headers", "stalled body", "heartbeats"} {
		t.Run(phase, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					return
				}
				if phase == "headers" {
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				flusher := w.(http.Flusher)
				fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"first"}}]}`+"\n\n")
				flusher.Flush()
				if phase == "stalled body" {
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				for deadline := time.Now().Add(2 * idle); time.Now().Before(deadline); {
					fmt.Fprint(w, ": alive\n\n")
					flusher.Flush()
					time.Sleep(idle / 10)
				}
				fmt.Fprint(w, "data: "+`{"choices":[{"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			defer close(release)
			c, err := New(Chat, srv.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			c.idleTimeout = idle
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var terminal llm.StreamEvent
			for ev := range c.Stream(ctx, llm.Model{ID: "test"}, llm.Context{}, llm.StreamOptions{}) {
				terminal = ev
			}
			if phase == "heartbeats" {
				if terminal.Kind != llm.StreamEventDone {
					t.Fatalf("active stream ended: %+v", terminal)
				}
			} else if terminal.Kind != llm.StreamEventError || !strings.Contains(terminal.ErrorMessage, "timed out waiting") {
				t.Fatalf("did not time out stalled stream: %+v", terminal)
			}
			if phase == "stalled body" && plain(terminal.Message.Content) != "first" {
				t.Fatal("lost partial text")
			}
		})
	}
}

func TestProtocolErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		name, api, key string
		status         int
		body           string
		code           orierrors.Code
	}{
		{"missing", Chat, "", 401, `{"error":{"message":"unauthorized"}}`, orierrors.CodeProviderAPIKeyMissing},
		{"missing Anthropic credential", Anthropic, "", 401, `{"error":{"type":"authentication_error","message":"unauthorized"}}`, orierrors.CodeProviderAPIKeyMissing},
		{"rejected", Responses, "configured", 401, `{"error":{"message":"unauthorized"}}`, orierrors.CodeProviderAuthenticationFailed},
		{"unrelated", Anthropic, "", 500, `{"error":{"message":"api key service unavailable"}}`, orierrors.CodeProviderRequestFailed},
		{"chat stream", Chat, "configured", 200, "data: " + `{"error":{"code":"invalid_api_key","message":"denied"}}` + "\n\n", orierrors.CodeProviderAuthenticationFailed},
		{"messages stream", Anthropic, "configured", 200, "data: " + `{"type":"error","error":{"type":"authentication_error","message":"denied"}}` + "\n\n", orierrors.CodeProviderAuthenticationFailed},
		{"responses stream", Responses, "", 200, "data: " + `{"type":"error","code":"missing_api_key","message":"denied"}` + "\n\n", orierrors.CodeProviderAPIKeyMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status); io.WriteString(w, tc.body) }))
			defer srv.Close()
			c, err := New(tc.api, srv.URL, tc.key)
			if err != nil {
				t.Fatal(err)
			}
			var last llm.StreamEvent
			for last = range c.Stream(t.Context(), llm.Model{ID: "example", Provider: "named"}, llm.Context{}, llm.StreamOptions{}) {
			}
			var structured *orierrors.Error
			if !errors.As(last.Err, &structured) || structured.Code != tc.code || structured.Context["provider"] != "named" || last.ErrorMessage != last.Message.ErrorMessage {
				t.Fatalf("terminal %+v, error %+v", last, structured)
			}
			if tc.status != 200 && structured.Context["http_status"] != tc.status {
				t.Fatalf("HTTP status lost: %+v", structured)
			}
		})
	}
}
