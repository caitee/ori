// Package app wires the new runtime.Agent to ori's existing surfaces:
// channels, TUI, cron, subagents. The dispatcher in this file is
// the one object every integration talks to.
//
// Responsibilities:
//
//   - consume bus.InboundMessage (channels, cron, TUI)
//   - route "/command" inputs to the command handler
//   - otherwise submit the message to the runtime.Agent, cancelling or
//     steering any in-flight run for the same session as appropriate
//   - fan runtime.Event out to subscribers (the CLI TUI subscribes directly;
//     channels consume the OutboundMessage published after agent_end)
//   - after agent_end, publish an OutboundMessage with the final assistant
//     text + reasoning for channels to consume
package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ori/internal/bus"
	"ori/internal/errors"
	"ori/internal/llm"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/skills"
	"ori/internal/tool"
	"ori/internal/tool/mcp"
)

// Dispatcher is the glue between bus-driven inputs and a runtime.Agent.
// It owns per-session cancellation, command routing, and event translation.
//
// Each conversation can reuse its agent for 30 minutes after a completed run.
type Dispatcher struct {
	deliver          func(context.Context, bus.OutboundMessage) error
	bus              bus.MessageBus
	sessionStore     session.SessionStore
	toolRegistry     tool.Registry
	settings         atomic.Pointer[AgentSettings]
	agents           map[string]*sessionAgent
	agentIdleTimeout time.Duration
	commands         map[string]Command
	skillLoader      *skills.SkillLoader
	management       *ManagementService
	mcpManager       *mcp.MCPManager
	approvals        *CommandApprovals

	reasoningStates sync.Map // sessionKey -> bool

	// running tracks the latest run reserved for each session.
	mu             sync.Mutex
	running        map[string]*activeRun
	inboundWorkers sync.WaitGroup

	// runtime event fan-out: every listener sees every Agent's events,
	// filtered by SessionID on the subscriber side.
	rtMu             sync.RWMutex
	runtimeListeners map[int]func(runtime.Event)
	nextRTID         int

	// startTime is set by Run; exposed through Status.
	startTime time.Time

	// subagent provides the spawn tool's backing implementation. May be nil.
	subagents SubagentSpawner
}

type activeRun struct {
	reusable  *sessionAgent // published to the idle cache only after this run finishes
	ctx       context.Context
	previous  *activeRun
	route     bus.Origin
	accepting bool
	agent     *runtime.Agent
	pending   []runtime.AgentMessage
	done      chan struct{}
	cancel    context.CancelFunc
}

// CommandHandler adapts simple text commands into the metadata-aware registry.
type CommandHandler func(ctx context.Context, d *Dispatcher, args string, inbound bus.InboundMessage) (string, error)

// DispatcherOptions configures a dispatcher and its initial agent settings.
type DispatcherOptions struct {
	Deliver      func(context.Context, bus.OutboundMessage) error
	Bus          bus.MessageBus
	SessionStore session.SessionStore
	ToolRegistry tool.Registry
	SkillLoader  *skills.SkillLoader
	Management   *ManagementService
	MCPManager   *mcp.MCPManager
	Subagents    SubagentSpawner
	Approvals    *CommandApprovals
	Settings     AgentSettings
}

// SubagentSpawner provides session-scoped control of background tasks.
type SubagentSpawner interface {
	CancelBySession(sessionKey string) int
	GetRunningCount() int
}

// NewDispatcher builds a Dispatcher with the default command set.
func NewDispatcher(opts DispatcherOptions) *Dispatcher {
	d := &Dispatcher{
		deliver:          opts.Deliver,
		bus:              opts.Bus,
		sessionStore:     opts.SessionStore,
		toolRegistry:     opts.ToolRegistry,
		agents:           map[string]*sessionAgent{},
		agentIdleTimeout: 30 * time.Minute,
		skillLoader:      opts.SkillLoader,
		management:       opts.Management,
		subagents:        opts.Subagents,
		mcpManager:       opts.MCPManager,
		approvals:        opts.Approvals,
		commands:         map[string]Command{},
		running:          map[string]*activeRun{},
		runtimeListeners: map[int]func(runtime.Event){},
	}
	d.settings.Store(&opts.Settings)
	RegisterDefaultCommands(d)
	return d
}

// ReasoningEnabled reports the effective reasoning flag for a session.
func (d *Dispatcher) ReasoningEnabled(sessionKey string) bool {
	if v, ok := d.reasoningStates.Load(sessionKey); ok {
		return v.(bool)
	}
	return d.settings.Load().EnableReasoning
}

// SetReasoning overrides the reasoning flag for a session.
func (d *Dispatcher) SetReasoning(sessionKey string, v bool) {
	d.reasoningStates.Store(sessionKey, v)
}

// Subagents returns the spawner (possibly nil) attached to this dispatcher.
func (d *Dispatcher) Subagents() SubagentSpawner { return d.subagents }

// SubscribeRuntimeEvents registers a listener for every runtime.Event emitted
// by any Agent the Dispatcher spawns. The returned function unsubscribes.
// Listeners are invoked synchronously during event emission, so they must not
// block for long periods — typical consumers forward the event into their own
// channel / bubbletea program and return.
func (d *Dispatcher) SubscribeRuntimeEvents(fn func(runtime.Event)) func() {
	d.rtMu.Lock()
	id := d.nextRTID
	d.nextRTID++
	d.runtimeListeners[id] = fn
	d.rtMu.Unlock()

	return func() {
		d.rtMu.Lock()
		delete(d.runtimeListeners, id)
		d.rtMu.Unlock()
	}
}

func (d *Dispatcher) fanoutRuntimeEvent(e runtime.Event) {
	d.rtMu.RLock()
	fns := make([]func(runtime.Event), 0, len(d.runtimeListeners))
	for _, fn := range d.runtimeListeners {
		fns = append(fns, fn)
	}
	d.rtMu.RUnlock()
	for _, fn := range fns {
		fn(e)
	}
}

// Model returns the default model the dispatcher will use.
func (d *Dispatcher) Model() llm.Model {
	return d.settings.Load().Model
}

// Approvals returns the command approval broker, when configured.
func (d *Dispatcher) Approvals() *CommandApprovals { return d.approvals }

// Management returns the app management service, when configured.
func (d *Dispatcher) Management() *ManagementService { return d.management }

// Bus returns the dispatcher's message bus. Used by CLI / channels that need
// to publish inbound or consume outbound without holding the whole App.
func (d *Dispatcher) Bus() bus.MessageBus { return d.bus }

// StartTime reports when Run was first invoked.
func (d *Dispatcher) StartTime() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startTime
}

// ActiveCount returns the number of in-flight agents.
func (d *Dispatcher) ActiveCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.running)
}

// Session returns the session for a session key (creates on demand).
func (d *Dispatcher) Session(key string) (*session.Session, error) {
	return d.sessionStore.GetOrCreate(key)
}

// ResetSession clears the transcript for a session.
func (d *Dispatcher) ResetSession(key string) error {
	run, _ := d.reserveRun(context.Background(), key, true)
	defer d.finishRun(key, run)
	return d.resetReservedSession(key, run)
}

func (d *Dispatcher) resetReservedSession(key string, run *activeRun) error {
	if run.previous != nil {
		<-run.previous.done
	}
	if err := d.sessionStore.Reset(key); err != nil {
		return err
	}
	if d.approvals != nil {
		d.approvals.ForgetSession(key)
	}
	d.takeIdleAgent(key)
	return nil
}

// AbortSession cancels the in-flight agent for a session. Returns true
// if a cancellation happened.
func (d *Dispatcher) AbortSession(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	run := d.running[key]
	for p := run; p != nil; p = p.previous {
		p.cancel()
	}
	return run != nil
}

// reserveRun establishes session order before the inbound loop dispatches work.
// Resets cancel outstanding work. Direct calls wait for idle.
func (d *Dispatcher) reserveRun(ctx context.Context, key string, interrupt bool) (*activeRun, error) {
	for {
		d.mu.Lock()
		previous := d.running[key]
		if previous == nil || interrupt {
			runCtx, cancel := context.WithCancel(ctx)
			run := &activeRun{ctx: runCtx, cancel: cancel, done: make(chan struct{})}
			if previous != nil {
				for p := previous; p != nil; p = p.previous {
					p.cancel()
				}
				run.previous = previous
			}
			d.running[key] = run
			d.mu.Unlock()
			return run, nil
		}
		d.mu.Unlock()
		select {
		case <-previous.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// takeIdleAgent transfers ownership to the session's reserved run.
func (d *Dispatcher) takeIdleAgent(key string) *sessionAgent {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.agents[key]
	if entry != nil {
		delete(d.agents, key)
		entry.timer.Stop()
		if !time.Now().Before(entry.expires) {
			return nil
		}
	}
	return entry
}

func (d *Dispatcher) finishRun(key string, run *activeRun) {
	run.cancel()
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry := run.reusable; entry != nil {
		entry.expires = time.Now().Add(d.agentIdleTimeout)
		entry.timer = time.AfterFunc(d.agentIdleTimeout, func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.agents[key] == entry {
				delete(d.agents, key)
			}
		})
		d.agents[key] = entry
		run.reusable = nil
	}
	if d.running[key] == run {
		delete(d.running, key)
	}
	run.previous = nil
	close(run.done)
}

// Run consumes inbound messages until ctx is cancelled. It blocks.
func (d *Dispatcher) Run(ctx context.Context) error {
	d.mu.Lock()
	d.startTime = time.Now()
	d.mu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		d.inboundWorkers.Wait()
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, entry := range d.agents {
			entry.timer.Stop()
		}
		clear(d.agents)
	}()
	defer cancel()
	inbound := d.bus.ConsumeInbound()
	slog.Info("dispatcher started, waiting for inbound messages")

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-inbound:
			if !ok {
				slog.Info("dispatcher: inbound channel closed")
				return nil
			}
			d.handleInbound(ctx, msg)
		}
	}
}

// ProcessDirect runs a one-shot prompt without going through the inbound
// channel. Returns the final OutboundMessage. Used by cron, tests, and the
// -m single-shot CLI mode.
func (d *Dispatcher) ProcessDirect(ctx context.Context, content, sessionKey, channel, chatID string) (*bus.OutboundMessage, error) {
	msg := bus.InboundMessage{
		Channel:    channel,
		SenderID:   "user",
		ChatID:     chatID,
		Content:    content,
		SessionKey: sessionKey,
	}
	msg.SessionKey = msg.EffectiveSessionKey()
	run, err := d.reserveRun(ctx, msg.SessionKey, false)
	if err != nil {
		return nil, err
	}
	defer d.finishRun(msg.SessionKey, run)
	return d.runTurn(run, msg)
}

// handleInbound dispatches commands or runs a turn and publishes the result.
func (d *Dispatcher) handleInbound(ctx context.Context, inbound bus.InboundMessage) {
	inbound.SessionKey = inbound.EffectiveSessionKey()
	if !inbound.Background && strings.HasPrefix(inbound.Content, "/") {
		if result, handled := d.runCommand(ctx, inbound.Content, inbound); handled {
			if result != nil && result.ResetSession {
				run, _ := d.reserveRun(ctx, inbound.SessionKey, true)
				d.inboundWorkers.Add(1)
				go func() {
					defer d.inboundWorkers.Done()
					defer d.finishRun(inbound.SessionKey, run)
					if err := d.resetReservedSession(inbound.SessionKey, run); err != nil {
						result = &CommandResult{Text: fmt.Sprintf("Could not reset session: %v", err)}
					}
					if out := d.outboundFromCommandResult(inbound, result); out != nil {
						d.publish(ctx, *out)
					}
				}()
				return
			}
			if result != nil && result.PromptReplacement != "" {
				inbound.Content = result.PromptReplacement
			} else {
				if out := d.outboundFromCommandResult(inbound, result); out != nil {
					d.publish(ctx, *out)
				}
				return
			}
		}
	}

	route := bus.Origin{Channel: inbound.Channel, ChatID: inbound.ChatID, SessionKey: inbound.SessionKey, SenderID: inbound.SenderID}
	d.mu.Lock()
	previous := d.running[inbound.SessionKey]
	if !inbound.Background && previous != nil && previous.accepting && previous.route == route && previous.ctx.Err() == nil {
		msg := userPrompt(inbound)
		if previous.agent != nil {
			previous.agent.Steer(msg)
		} else {
			previous.pending = append(previous.pending, msg)
		}
		d.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	run := &activeRun{ctx: runCtx, cancel: cancel, done: make(chan struct{}), previous: previous, route: route, accepting: !inbound.Background}
	d.running[inbound.SessionKey] = run
	d.mu.Unlock()
	d.inboundWorkers.Add(1)
	go func() {
		defer d.inboundWorkers.Done()
		defer d.finishRun(inbound.SessionKey, run)
		if run.previous != nil {
			<-run.previous.done
		}
		if run.ctx.Err() != nil {
			return
		}
		out, err := d.runTurn(run, inbound)
		if err != nil {
			slog.Error("dispatcher: runTurn failed", "error", err, "session", inbound.SessionKey)
			// Format error for user and publish as outbound message
			reason := llm.StopReasonError
			if run.ctx.Err() != nil {
				reason = llm.StopReasonAborted
			}
			userMsg := errors.FormatUserMessage(err)
			d.publish(ctx, bus.OutboundMessage{
				SessionKey: inbound.SessionKey,
				Channel:    inbound.Channel,
				ChatID:     inbound.ChatID,
				Content:    userMsg,
				Metadata:   map[string]any{"stop_reason": string(reason), bus.OutboundMetadataPromptTime: inbound.Timestamp},
				ReplyTo:    inbound.SenderID,
			})
			return
		}
		if out != nil {
			d.publish(ctx, *out)
		}
	}()
}

func (d *Dispatcher) publish(ctx context.Context, msg bus.OutboundMessage) {
	if d.deliver != nil {
		if err := d.deliver(ctx, msg); err != nil {
			slog.Warn("could not deliver reply", "channel", msg.Channel, "error", err)
		}
		return
	}
	d.bus.PublishOutbound(msg)
}
