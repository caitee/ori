package runtime

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"ori/internal/llm"
	"ori/internal/tool"
)

// Agent is a stateful wrapper around the low-level loop. It owns the
// transcript, event listeners, steering / follow-up queues, and the cancel
// controls for the active run.
type Agent struct {
	mu         sync.Mutex
	state      *AgentState
	listeners  []eventListener
	nextListID int

	steering *PendingMessageQueue
	followUp *PendingMessageQueue

	streamFn          llm.StreamFn
	convertToLLM      ConvertToLLM
	transformContext  TransformContext
	getAPIKey         GetAPIKey
	shouldStopAfter   ShouldStopAfter
	beforeToolCall    BeforeToolCall
	afterToolCall     AfterToolCall
	toolExecution     tool.ExecutionMode
	sessionID         string
	temperature       float64
	maxTokens         int
	maxToolIterations int

	activeCancel context.CancelFunc
	activeDone   chan struct{}
}

type eventListener struct {
	id     int
	notify func(Event)
}

// New builds an Agent from Options. StreamFn and ConvertToLLM are required.
func New(opts Options) (*Agent, error) {
	if opts.StreamFn == nil {
		return nil, errors.New("runtime.New: StreamFn is required")
	}
	convert := opts.ConvertToLLM
	if convert == nil {
		convert = DefaultConvertToLLM
	}

	steeringMode := opts.SteeringMode
	if steeringMode == "" {
		steeringMode = QueueOneAtAtTime
	}
	followUpMode := opts.FollowUpMode
	if followUpMode == "" {
		followUpMode = QueueOneAtAtTime
	}

	a := &Agent{
		state:             newState(opts),
		steering:          newQueue(steeringMode),
		followUp:          newQueue(followUpMode),
		streamFn:          opts.StreamFn,
		convertToLLM:      convert,
		transformContext:  opts.TransformContext,
		getAPIKey:         opts.GetAPIKey,
		shouldStopAfter:   opts.ShouldStopAfter,
		beforeToolCall:    opts.BeforeToolCall,
		afterToolCall:     opts.AfterToolCall,
		toolExecution:     opts.ToolExecution,
		sessionID:         opts.SessionID,
		temperature:       opts.Temperature,
		maxTokens:         opts.MaxTokens,
		maxToolIterations: opts.MaxToolIterations,
	}
	return a, nil
}

// State returns the underlying AgentState. Callers can observe or mutate the
// settable fields through it; the returned pointer is shared, not a copy.
func (a *Agent) State() *AgentState { return a.state }

// Snapshot returns an immutable view of the state.
func (a *Agent) Snapshot() AgentStateSnapshot { return a.state.Snapshot() }

// Subscribe registers an event listener and returns an unsubscribe function.
// Listeners are invoked in registration order, synchronously during event
// emission. Listeners must not block for long periods.
func (a *Agent) Subscribe(fn func(Event)) func() {
	a.mu.Lock()
	id := a.nextListID
	a.nextListID++
	a.listeners = append(a.listeners, eventListener{id: id, notify: fn})
	a.mu.Unlock()

	return func() {
		a.mu.Lock()
		i := slices.IndexFunc(a.listeners, func(l eventListener) bool { return l.id == id })
		if i >= 0 {
			// An in-flight emission may still be iterating the previous slice.
			a.listeners = slices.Concat(a.listeners[:i], a.listeners[i+1:])
		}
		a.mu.Unlock()
	}
}

func (a *Agent) emit(e Event) {
	a.mu.Lock()
	listeners := a.listeners
	a.mu.Unlock()
	for _, listener := range listeners {
		listener.notify(e)
	}
	a.reduce(e)
}

// reduce updates AgentState in response to lifecycle events.
func (a *Agent) reduce(e Event) {
	switch e.Kind {
	case EventMessageStart:
		// Streaming assistant messages arrive here too; we only set
		// streamingMessage for message_update events.
	case EventMessageUpdate:
		if data, ok := e.MessageUpdate(); ok {
			a.state.setStreamingMessage(data.Partial)
		}
	case EventMessageEnd:
		if data, ok := e.MessageEnd(); ok {
			a.state.appendMessage(data.Message)
			a.state.setStreamingMessage(nil)
		}
	case EventToolExecutionStart:
		if data, ok := e.ToolStart(); ok {
			a.state.addPending(data.ToolCallID)
		}
	case EventToolExecutionEnd:
		if data, ok := e.ToolEnd(); ok {
			a.state.removePending(data.ToolCallID)
		}
	case EventAgentEnd:
		a.state.setStreamingMessage(nil)
	}
}

// Steer injects a message that runs after the current turn finishes.
func (a *Agent) Steer(m AgentMessage) { a.steering.Enqueue(m) }

// DrainSteering returns the next batch of steering inputs left unconsumed when a run finished.
func (a *Agent) DrainSteering() []AgentMessage { return a.steering.Drain() }

// FollowUp injects a message that runs only after the agent would otherwise stop.
func (a *Agent) FollowUp(m AgentMessage) { a.followUp.Enqueue(m) }

// ClearQueues drops all steering and follow-up messages.
func (a *Agent) ClearQueues() {
	a.steering.Clear()
	a.followUp.Clear()
}

// HasQueued reports whether either queue has pending messages.
func (a *Agent) HasQueued() bool {
	return a.steering.HasItems() || a.followUp.HasItems()
}

// Abort cancels the active run, if any. It returns immediately; use
// WaitForIdle to observe completion.
func (a *Agent) Abort() {
	a.mu.Lock()
	cancel := a.activeCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// WaitForIdle returns a channel that closes when the active run finishes.
// If there is no active run, the returned channel is already closed.
func (a *Agent) WaitForIdle() <-chan struct{} {
	a.mu.Lock()
	done := a.activeDone
	a.mu.Unlock()
	if done == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return done
}

// Prompt starts a new turn cycle with the provided input. If input is a
// string, it is lifted to a UserMessage; if it implements AgentMessage it is
// used directly. Returns when the agent stops.
func (a *Agent) Prompt(ctx context.Context, input any) error {
	msgs, err := a.normalizePrompt(input)
	if err != nil {
		return err
	}
	return a.run(ctx, msgs)
}

// Continue resumes the loop from the current transcript. The last message
// must be a user or tool-result message.
func (a *Agent) Continue(ctx context.Context) error {
	return a.run(ctx, nil)
}

// Reset clears transcript, runtime state, and queued messages.
func (a *Agent) Reset() {
	a.state.SetMessages(nil)
	a.state.setStreaming(false)
	a.state.setError("")
	a.ClearQueues()
}

// run wraps a loop entry point with activeRun lifecycle bookkeeping.
func (a *Agent) run(parent context.Context, prompts []AgentMessage) error {
	a.mu.Lock()
	if a.activeCancel != nil {
		a.mu.Unlock()
		return errors.New("agent is already processing a prompt; use Steer / FollowUp or wait for completion")
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	a.activeCancel = cancel
	a.activeDone = done
	a.mu.Unlock()

	a.state.setStreaming(true)
	a.state.setError("")

	tools := a.state.Tools()
	toolIndex := make(map[string]tool.AgentTool, len(tools))
	for _, t := range tools {
		toolIndex[t.Name()] = t
	}
	cfg := loopConfig{
		model:               a.state.Model(),
		thinkingLevel:       a.state.ThinkingLevel(),
		temperature:         a.temperature,
		maxTokens:           a.maxTokens,
		maxToolIterations:   a.maxToolIterations,
		systemPrompt:        a.state.SystemPrompt,
		sessionID:           a.sessionID,
		tools:               tools,
		toolIndex:           toolIndex,
		toolExecution:       a.toolExecution,
		streamFn:            a.streamFn,
		convertToLLM:        a.convertToLLM,
		transformContext:    a.transformContext,
		getAPIKey:           a.getAPIKey,
		shouldStopAfter:     a.shouldStopAfter,
		beforeToolCall:      a.beforeToolCall,
		afterToolCall:       a.afterToolCall,
		sink:                a.emit,
		getSteeringMessages: a.steering.Drain,
		getFollowUpMessages: a.followUp.Drain,
	}

	err := runAgentLoop(ctx, a.state.Messages(), prompts, cfg)
	if err != nil {
		a.state.setError(err.Error())
	}

	a.mu.Lock()
	a.state.setStreaming(false)
	a.activeCancel = nil
	a.activeDone = nil
	close(done)
	a.mu.Unlock()
	return err
}

func (a *Agent) normalizePrompt(input any) ([]AgentMessage, error) {
	switch v := input.(type) {
	case nil:
		return nil, errors.New("Prompt: nil input")
	case string:
		msg := llm.UserMessage{
			Content:   []llm.Content{llm.TextContent{Text: v}},
			Timestamp: time.Now(),
		}
		return []AgentMessage{WrapLLM(msg)}, nil
	case llm.Message:
		return []AgentMessage{WrapLLM(v)}, nil
	case AgentMessage:
		return []AgentMessage{v}, nil
	case []AgentMessage:
		return v, nil
	}
	return nil, errors.New("Prompt: unsupported input type")
}

// DefaultConvertToLLM is the fallback ConvertToLLM: it unwraps any llm.Message
// and drops everything else.
func DefaultConvertToLLM(msgs []AgentMessage) ([]llm.Message, error) {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if underlying, ok := Unwrap(m); ok {
			out = append(out, underlying)
		}
	}
	return out, nil
}
