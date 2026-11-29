package app

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"time"

	"ori/internal/bus"
	"ori/internal/llm"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/tool"
)

// runTurn owns the reserved session until the agent consumes all accepted inputs.
func (d *Dispatcher) runTurn(run *activeRun, inbound bus.InboundMessage) (*bus.OutboundMessage, error) {
	unlock, err := d.sessionStore.LockTurn(run.ctx, inbound.SessionKey)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return d.runLockedTurn(run, inbound, nil)
}

type reminderTurn struct {
	occurrence string
	checkpoint func() error
}

func (d *Dispatcher) runLockedTurn(run *activeRun, inbound bus.InboundMessage, reminder *reminderTurn) (*bus.OutboundMessage, error) {
	ctx := bus.WithOrigin(run.ctx, bus.Origin{Channel: inbound.Channel, ChatID: inbound.ChatID, SessionKey: inbound.SessionKey, SenderID: inbound.SenderID})
	settings := d.settings.Load()
	enabled := settings.EnableReasoning
	if v, ok := d.reasoningStates.Load(inbound.SessionKey); ok {
		enabled = v.(bool)
	}
	tools := d.toolsForTurn(inbound.Content)
	cached := d.takeIdleAgent(inbound.SessionKey)
	var a *runtime.Agent
	if reminder == nil && cached != nil && cached.settings == settings {
		current, err := d.sessionStore.Revision(inbound.SessionKey)
		if err == nil && os.SameFile(current, cached.revision) && current.Size() == cached.revision.Size() && current.ModTime().Equal(cached.revision.ModTime()) {
			a = cached.agent
		}
	}
	persister := newTranscriptPersister(inbound.SessionKey, d.sessionStore)
	if a == nil {
		sess, err := d.sessionStore.GetOrCreate(inbound.SessionKey)
		if err != nil {
			return nil, err
		}
		var beforeTool runtime.BeforeToolCall
		if reminder != nil {
			persister.occurrence = reminder.occurrence
			// A completed transcript may already be durable if the host stopped
			// before cron saved its reply. Recover it without another model call.
			for i := len(sess.Messages) - 1; i >= 0; i-- {
				m := sess.Messages[i]
				if m.ReminderOccurrence == reminder.occurrence {
					text, _ := ExtractFinalAssistant(messagesFromSession(&session.Session{Messages: []session.Message{m}}))
					return &bus.OutboundMessage{Content: text}, nil
				}
			}
			persister.staged = sess
			beforeTool = func(ctx context.Context, _ runtime.BeforeToolCallContext) (*runtime.BeforeToolCallResult, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if err := reminder.checkpoint(); err != nil {
					return nil, err
				}
				return nil, persister.commit()
			}
		}
		a, err = runtime.New(runtime.Options{
			SystemPrompt:      settings.SystemPrompt,
			Model:             settings.Model,
			Temperature:       settings.Temperature,
			MaxTokens:         settings.MaxTokens,
			MaxToolIterations: settings.MaxToolIterations,
			Tools:             tools,
			StreamFn:          settings.StreamFn,
			BeforeToolCall:    beforeTool,
			ThinkingLevel:     settings.thinkingLevel(enabled),
			TransformContext:  settings.TransformContext,
			SessionID:         inbound.SessionKey,
			InitialHistory:    messagesFromSession(sess),
		})
		if err != nil {
			return nil, err
		}
	} else {
		a.State().SetTools(tools)
		a.State().SetThinkingLevel(settings.thinkingLevel(enabled))
	}

	// Persist runtime messages as they finish and collect the final reply for the channel.
	final := newFinalCollector()
	unsubFinal := a.Subscribe(final.handle)
	defer unsubFinal()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	unsubPersist := a.Subscribe(func(e runtime.Event) {
		persister.handle(e)
		if persister.err != nil {
			cancel()
		}
	})
	defer unsubPersist()

	if reminder == nil {
		unsubFanout := a.Subscribe(func(e runtime.Event) {
			if e.SessionID == "" {
				e.SessionID = inbound.SessionKey
			}
			d.fanoutRuntimeEvent(e)
		})
		defer unsubFanout()
	}

	prompts := []runtime.AgentMessage{userPrompt(inbound)}
	d.mu.Lock()
	run.agent = a
	for _, m := range run.pending {
		a.Steer(m)
	}
	run.pending = nil
	d.mu.Unlock()
	var promptErr error
	for {
		promptErr = a.Prompt(ctx, prompts)
		// A message may arrive between the runtime's final queue check and AgentEnd.
		// Claim any unconsumed input before relinquishing this session reservation.
		d.mu.Lock()
		prompts = a.DrainSteering()
		if len(prompts) == 0 || ctx.Err() != nil {
			if ctx.Err() != nil {
				a.ClearQueues()
			}
			run.accepting = false
			run.agent = nil
			d.mu.Unlock()
			break
		}
		d.mu.Unlock()
	}

	if persister.err != nil {
		return nil, fmt.Errorf("save session transcript: %w", persister.err)
	}

	finalText, finalReasoning, stopReason, incompleteReason := final.Result()

	if promptErr != nil {
		return nil, promptErr
	}
	if err := persister.commit(); err != nil {
		return nil, fmt.Errorf("save session transcript: %w", err)
	}

	if reminder == nil {
		if revision, err := d.sessionStore.Revision(inbound.SessionKey); err == nil {
			run.reusable = &sessionAgent{agent: a, settings: settings, revision: revision}
		}
	}

	// The local CLI also consumes empty terminal replies as completion signals.
	if inbound.Channel != "cli" && finalText == "" && finalReasoning == "" {
		return nil, nil
	}
	metadata := map[string]any{bus.OutboundMetadataAgentEventFinal: true, bus.OutboundMetadataPromptTime: inbound.Timestamp}
	if stopReason != "" {
		metadata["stop_reason"] = string(stopReason)
	}
	if incompleteReason != "" {
		metadata["incomplete_reason"] = incompleteReason
	}
	return &bus.OutboundMessage{
		SessionKey: inbound.SessionKey,
		Channel:    inbound.Channel,
		ChatID:     inbound.ChatID,
		Content:    finalText,
		ReplyTo:    inbound.SenderID,
		Reasoning:  finalReasoning,
		Metadata:   metadata,
	}, nil
}

func userPrompt(inbound bus.InboundMessage) runtime.AgentMessage {
	ts := inbound.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	return runtime.WrapLLM(llm.UserMessage{Content: session.Text(inbound.Content), Timestamp: ts})
}

func (d *Dispatcher) toolsForTurn(userText string) []tool.AgentTool {
	base := d.toolRegistry.All()
	if d.mcpManager == nil {
		return base
	}
	const dynamicMCPToolLimit = 8
	dynamic := d.mcpManager.RelevantDirectTools(userText, dynamicMCPToolLimit)
	if len(dynamic) == 0 {
		return base
	}
	out := make([]tool.AgentTool, 0, len(base)+len(dynamic))
	seen := map[string]bool{}
	for _, item := range base {
		if item == nil {
			continue
		}
		seen[item.Name()] = true
		out = append(out, item)
	}
	for _, item := range dynamic {
		if item == nil || seen[item.Name()] {
			continue
		}
		seen[item.Name()] = true
		out = append(out, item)
	}
	return out
}

// AgentSettings is the immutable configuration shared by foreground and child agents.
type AgentSettings struct {
	Model                         llm.Model
	StreamFn                      llm.StreamFn
	Temperature                   float64
	MaxTokens, MaxToolIterations  int
	EnableReasoning               bool
	ReasoningEffort, SystemPrompt string
	TransformContext              runtime.TransformContext
}

func (s *AgentSettings) thinkingLevel(enabled bool) string {
	if enabled {
		return cmp.Or(s.ReasoningEffort, "medium")
	}
	return ""
}

type sessionAgent struct {
	revision os.FileInfo
	timer    *time.Timer
	expires  time.Time
	agent    *runtime.Agent
	settings *AgentSettings
}
