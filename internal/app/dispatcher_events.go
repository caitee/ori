package app

import (
	"log/slog"
	"net/url"

	"strings"
	"sync"

	"ori/internal/llm"
	"ori/internal/runtime"
	"ori/internal/session"
)

// finalCollector listens on an Agent's runtime event stream and captures the
// final assistant text + reasoning at EventAgentEnd. The Dispatcher uses it
// to build the OutboundMessage that channels publish after a turn completes.
type finalCollector struct {
	mu               sync.Mutex
	text             string
	reasoning        string
	stopReason       llm.StopReason
	incompleteReason string
}

func newFinalCollector() *finalCollector { return &finalCollector{} }

func (f *finalCollector) handle(e runtime.Event) {
	if e.Kind != runtime.EventAgentEnd {
		return
	}
	data, ok := e.AgentEnd()
	if !ok {
		return
	}
	text, reasoning := ExtractFinalAssistant(data.Messages)
	f.mu.Lock()
	f.text = text
	f.reasoning = reasoning
	if n := len(data.Messages); n > 0 {
		msg, _ := runtime.Unwrap(data.Messages[n-1])
		if a, ok := msg.(llm.AssistantMessage); ok {
			f.stopReason = a.StopReason
			f.incompleteReason = a.IncompleteReason
		}
	}
	f.mu.Unlock()
}

func (f *finalCollector) Result() (string, string, llm.StopReason, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text, f.reasoning, f.stopReason, f.incompleteReason
}

// transcriptPersister commits completed messages in runtime order, including steering inputs.
type transcriptPersister struct {
	occurrence string
	staged     *session.Session
	key        string
	err        error
	store      session.SessionStore
}

func newTranscriptPersister(key string, store session.SessionStore) *transcriptPersister {
	return &transcriptPersister{key: key, store: store}
}

func (p *transcriptPersister) handle(e runtime.Event) {
	data, ok := e.MessageEnd()
	if !ok {
		return
	}
	underlying, ok := runtime.Unwrap(data.Message)
	if !ok {
		return
	}

	switch m := underlying.(type) {
	case llm.UserMessage:
		p.append(session.Message{Role: "user", Content: m.Content, Timestamp: m.Timestamp})
	case llm.AssistantMessage:
		msg := session.FromAssistant(m)
		msg.CompletedAt = e.Timestamp
		p.append(msg)
	case llm.ToolResultMessage:
		msg := session.FromToolResult(m)
		msg.CompletedAt = e.Timestamp
		p.append(msg)
	default:
		slog.Debug("transcriptPersister: skipping unknown message type", "kind", e.Kind)
	}
}

func (p *transcriptPersister) append(msg session.Message) {
	if p.staged != nil {
		// Before the first tool, a failed reminder attempt has no side effects.
		// Keep its input private until a successful response or the tool checkpoint.
		if msg.Role == "assistant" && msg.StopReason != string(llm.StopReasonToolUse) && msg.StopReason != string(llm.StopReasonError) && msg.StopReason != string(llm.StopReasonAborted) {
			msg.ReminderOccurrence = p.occurrence
		}
		p.staged.Messages = append(p.staged.Messages, msg)
		return
	}
	if p.err == nil {
		p.err = p.store.AppendMessage(p.key, msg)
	}
}

// commit publishes the staged reminder prefix atomically, then uses ordinary
// per-message persistence for tool results and the rest of the conversation.
func (p *transcriptPersister) commit() error {
	if p.staged != nil && p.err == nil {
		p.err = p.store.Save(p.staged)
		if p.err == nil {
			p.staged = nil
		}
	}
	return p.err
}

// ExtractFinalAssistant scans the run's new messages backwards for the last
// assistant answer and returns its concatenated text + thinking content.
func ExtractFinalAssistant(msgs []runtime.AgentMessage) (text, reasoning string) {
	for i := len(msgs) - 1; i >= 0; i-- {
		underlying, ok := runtime.Unwrap(msgs[i])
		if !ok {
			continue
		}
		am, ok := underlying.(llm.AssistantMessage)
		if !ok {
			continue
		}
		// Skip tool-calling intermediate assistants; we want the final
		// "answer" assistant whose stop reason is not toolUse.
		if am.StopReason == llm.StopReasonToolUse && i < len(msgs)-1 {
			continue
		}
		text, reasoning := assistantDisplayContent(am.Content)
		if text == "" && am.IncompleteReason != "" {
			return "Incomplete response: " + am.IncompleteReason, reasoning
		}
		if text == "" && am.StopReason == llm.StopReasonLength {
			return "The model reached its output limit before producing an answer.", reasoning
		}
		if text == "" && am.ErrorMessage != "" {
			return "Error: " + am.ErrorMessage, reasoning
		}
		return text, reasoning
	}
	return "", ""
}

// assistantDisplayContent is shared by live replies and the restored transcript.
// Keep source labels out of the model's text and limit links to web URLs.
func assistantDisplayContent(blocks []llm.Content) (string, string) {
	var text, reasoning strings.Builder
	var sources []string
	seen := map[string]bool{}
	for _, block := range blocks {
		switch b := block.(type) {
		case llm.ThinkingContent:
			reasoning.WriteString(b.Thinking)
		case llm.TextContent:
			if b.Phase == "commentary" {
				continue
			}
			text.WriteString(b.Text)
			for _, c := range b.Citations {
				key, label := c.FileID, c.Filename
				if c.URL != "" {
					u, err := url.Parse(c.URL)
					if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
						continue
					}
					key, label = c.URL, c.URL
					if c.Title != "" {
						label = c.Title + " — " + c.URL
					}
				}
				if label == "" {
					label = key
				}
				if key != "" && !seen[key] {
					seen[key] = true
					sources = append(sources, label)
				}
			}
		}
	}
	if len(sources) > 0 {
		text.WriteString("\n\n")
		text.WriteString(strings.Join(sources, "\n"))
	}
	return text.String(), reasoning.String()
}

func messagesFromSession(sess *session.Session) []runtime.AgentMessage {
	history := sess.LLMMessages()
	messages := make([]runtime.AgentMessage, len(history))
	for i, m := range history {
		messages[i] = runtime.WrapLLM(m)
	}
	return messages
}
