package runtime

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"ori/internal/llm"
	"ori/internal/tool"
)

// loopConfig holds the model, tools, hooks and queues for one run.
type loopConfig struct {
	model             llm.Model
	thinkingLevel     string
	temperature       float64
	maxTokens         int
	maxToolIterations int
	systemPrompt      func() string
	sessionID         string
	tools             []tool.AgentTool
	toolIndex         map[string]tool.AgentTool
	toolExecution     tool.ExecutionMode
	streamFn          llm.StreamFn
	convertToLLM      ConvertToLLM
	transformContext  TransformContext
	getAPIKey         GetAPIKey
	shouldStopAfter   ShouldStopAfter
	beforeToolCall    BeforeToolCall
	afterToolCall     AfterToolCall

	getSteeringMessages func() []AgentMessage
	getFollowUpMessages func() []AgentMessage

	sink EventSink
}

// runAgentLoop owns the transcript snapshot for this run. Both Prompt and
// Continue use the suffix after initialLen for hook and completion events.
func runAgentLoop(ctx context.Context, transcript, prompts []AgentMessage, cfg loopConfig) error {
	initialLen := len(transcript)
	cfg.emit(Event{Kind: EventAgentStart, Timestamp: time.Now()})
	defer func() { cfg.emitAgentEnd(transcript[initialLen:]) }()

	record := func(message AgentMessage) {
		transcript = append(transcript, message)
		cfg.emit(Event{Kind: EventMessageStart, Timestamp: time.Now(), Data: MessageStartData{Message: message}})
		cfg.emit(Event{Kind: EventMessageEnd, Timestamp: time.Now(), Data: MessageEndData{Message: message}})
	}
	for _, prompt := range prompts {
		record(prompt)
	}

	var runErr error
	toolRounds := 0
	for {
		if runErr = ctx.Err(); runErr != nil {
			break
		}
		cfg.emit(Event{Kind: EventTurnStart, Timestamp: time.Now()})
		assistant, err := requestAssistant(ctx, transcript, cfg)
		if err != nil {
			assistant = cfg.failedAssistant(assistant, err)
		}
		record(WrapLLM(assistant))

		var results []llm.ToolResultMessage
		toolTurn := assistant.StopReason == llm.StopReasonToolUse
		if toolTurn && ctx.Err() == nil {
			toolRounds++
			results = executeToolBatch(ctx, assistant, cfg)
			for _, result := range results {
				record(WrapLLM(result))
			}
		}
		cfg.emit(Event{Kind: EventTurnEnd, Timestamp: time.Now(), Data: TurnEndData{Assistant: assistant, ToolResults: results}})
		if err != nil {
			return err // The failed assistant, including any partial output, is already recorded.
		}
		if runErr = ctx.Err(); runErr != nil {
			break
		}
		// A truncated response can contain partial tool arguments. Leave queued
		// input for the next run and surface the provider's terminal status.
		if assistant.StopReason == llm.StopReasonIncomplete || assistant.StopReason == llm.StopReasonLength {
			return nil
		}
		continueTools := toolTurn && !earlyTerminate(results)
		if toolTurn && cfg.shouldStopAfter != nil {
			stop, err := cfg.shouldStopAfter(ctx, ShouldStopContext{
				Assistant: assistant, ToolResults: results, Transcript: transcript, NewMessages: transcript[initialLen:],
			})
			if err != nil {
				runErr = mapRuntimeError(err, "shouldStopAfter")
				break
			}
			continueTools = continueTools && !stop
		}
		if toolTurn && cfg.maxToolIterations > 0 && toolRounds >= cfg.maxToolIterations {
			if !continueTools {
				return nil // An explicit stop on the last allowed batch completed normally.
			}
			runErr = toolIterationLimitError(cfg.maxToolIterations)
			break
		}

		pending := cfg.getSteeringMessages()
		if len(pending) == 0 && !continueTools {
			pending = cfg.getFollowUpMessages()
			if len(pending) == 0 {
				return nil
			}
		}
		for _, message := range pending {
			record(message)
		}
	}

	// A failure between model calls has no streamed message of its own.
	record(WrapLLM(cfg.failedAssistant(llm.AssistantMessage{}, runErr)))
	return runErr
}

func (cfg loopConfig) failedAssistant(msg llm.AssistantMessage, err error) llm.AssistantMessage {
	msg.Content = slices.DeleteFunc(slices.Clone(msg.Content), func(c llm.Content) bool { _, ok := c.(llm.ToolCallContent); return ok })
	msg.ProviderState = nil
	msg.StopReason = llm.StopReasonError
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		msg.StopReason = llm.StopReasonAborted
	}
	msg.ErrorMessage = cmp.Or(msg.ErrorMessage, err.Error())
	msg.API = cmp.Or(msg.API, cfg.model.API)
	msg.Provider = cmp.Or(msg.Provider, cfg.model.Provider)
	msg.Model = cmp.Or(msg.Model, cfg.model.ID)
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now()
	}
	return msg
}

func requestAssistant(ctx context.Context, transcript []AgentMessage, cfg loopConfig) (llm.AssistantMessage, error) {
	prepared := transcript
	if cfg.transformContext != nil {
		out, err := cfg.transformContext(ctx, cloneMessages(prepared))
		if err != nil {
			return llm.AssistantMessage{}, mapRuntimeError(err, "transformContext")
		}
		prepared = out
	}

	llmMessages, err := cfg.convertToLLM(prepared)
	if err != nil {
		return llm.AssistantMessage{}, mapRuntimeError(err, "convertToLLM")
	}

	apiKey := ""
	if cfg.getAPIKey != nil {
		apiKey, err = cfg.getAPIKey(ctx, cfg.model.Provider)
		if err != nil {
			return llm.AssistantMessage{}, mapGetAPIKeyError(err, cfg.model.Provider)
		}
	}

	streamOpts := llm.StreamOptions{
		Reasoning:   cfg.thinkingLevel,
		SessionID:   cfg.sessionID,
		APIKey:      apiKey,
		Temperature: cfg.temperature,
		MaxTokens:   cfg.maxTokens,
	}
	llmCtx := llm.Context{
		SystemPrompt: cfg.systemPrompt(),
		Messages:     llmMessages,
		Tools:        toolDefs(cfg.tools),
	}
	if window := cfg.model.ContextWindow; window > 0 {
		if streamOpts.MaxTokens <= 0 {
			streamOpts.MaxTokens = cfg.model.MaxTokens
			if streamOpts.MaxTokens <= 0 {
				streamOpts.MaxTokens = min(4096, max(1, window/4))
			}
		}
		if err := fitContextWindow(&llmCtx, window, streamOpts.MaxTokens); err != nil {
			return llm.AssistantMessage{}, err
		}
	}
	return consumeStream(ctx, cfg.streamFn(ctx, cfg.model, llmCtx, streamOpts), cfg)
}

// consumeStream accumulates StreamEvent values into an AssistantMessage while
// emitting message_update events for UI consumers.
func consumeStream(
	ctx context.Context,
	stream llm.EventStream,
	cfg loopConfig,
) (llm.AssistantMessage, error) {
	var partial llm.AssistantMessage
	partial.Provider = cfg.model.Provider
	partial.API = cfg.model.API
	partial.Model = cfg.model.ID
	partial.Timestamp = time.Now()

	for {
		select {
		case <-ctx.Done():
			return partial, ctx.Err()
		case ev, ok := <-stream:
			if err := ctx.Err(); err != nil {
				return partial, err
			}
			if !ok {
				return partial, mapProviderError(nil, "stream closed without terminal event")
			}

			previousContent := partial.Content
			if ev.Partial != nil {
				partial = *ev.Partial
			}

			cfg.emit(Event{
				Kind:      EventMessageUpdate,
				Timestamp: time.Now(),
				Data: MessageUpdateData{
					Partial:     WrapLLM(partial),
					StreamEvent: ev,
				},
			})

			if ev.Kind != llm.StreamEventDone && ev.Kind != llm.StreamEventError {
				continue
			}
			if len(partial.Content) > 0 {
				previousContent = partial.Content
			}
			if ev.Message != nil {
				partial = *ev.Message
			}
			if ev.StopReason == llm.StopReasonAborted || (ev.StopReason != "" && (ev.Message == nil || partial.StopReason == "")) {
				partial.StopReason = ev.StopReason
			}
			if ev.Kind == llm.StreamEventError || partial.StopReason == llm.StopReasonError || partial.StopReason == llm.StopReasonAborted {
				if len(partial.Content) == 0 {
					partial.Content = previousContent
				}
				if partial.StopReason == llm.StopReasonAborted {
					return partial, context.Canceled
				}
				reason := cmp.Or(partial.ErrorMessage, ev.ErrorMessage)
				if reason == "" && ev.Err != nil {
					reason = ev.Err.Error()
				}
				reason = cmp.Or(reason, "provider stream failed")
				partial.ErrorMessage = reason
				return partial, mapProviderError(ev.Err, reason)
			}
			return partial, nil
		}
	}
}

// earlyTerminate reports whether every tool result in the batch is flagged
// terminate and there is at least one. Matches pi-mono's semantics: the hint
// only takes effect when all tools in the batch agree.
func earlyTerminate(trs []llm.ToolResultMessage) bool {
	if len(trs) == 0 {
		return false
	}
	for _, tr := range trs {
		if !tr.Terminate {
			return false
		}
	}
	return true
}

// toolDefs converts the runtime's AgentTool list to the slim llm.Tool defs
// that are visible to the model.
func toolDefs(tools []tool.AgentTool) []llm.Tool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]llm.Tool, 0, len(tools))
	for _, t := range tools {
		out = append(out, tool.Definition(t))
	}
	return out
}

func (cfg loopConfig) emit(e Event) {
	if cfg.sink != nil {
		if e.SessionID == "" {
			e.SessionID = cfg.sessionID
		}
		cfg.sink(e)
	}
}

func (cfg loopConfig) emitAgentEnd(newMessages []AgentMessage) {
	cfg.emit(Event{
		Kind:      EventAgentEnd,
		Timestamp: time.Now(),
		Data:      AgentEndData{Messages: newMessages},
	})
}
