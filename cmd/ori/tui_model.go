package main

import (
	"sync"
	"time"

	appcore "ori/internal/app"
	"ori/internal/bus"
	"ori/internal/llm"
	"ori/internal/runtime"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
)

// interactiveModel is the bubbletea model backing `ori agent` interactive
// mode. It subscribes directly to runtime.Event via the Dispatcher, plus the
// outbound channel for assistant final text (the dispatcher publishes an
// OutboundMessage after agent_end so every channel, including the TUI, gets
// the same payload).
type interactiveModel struct {
	textInput  textinput.Model
	dispatcher *appcore.Dispatcher
	sessionKey string
	chatID     string
	banner     string

	waiting          bool
	setCLIRoute      func(string, string)
	quitting         bool
	done             chan struct{}
	mu               sync.Mutex
	spinnerIdx       int
	responseReceived bool
	program          *tea.Program

	runtimeEvents chan runtime.Event
	outboundCh    <-chan bus.OutboundMessage
	unsubRuntime  func()

	pendingPrompts []submittedPrompt
	runSubmittedAt time.Time
	runtimeStarted bool
	stopRequested  bool
	tickPending    bool
	active         bool
	status         string // current agent status

	transcript       transcript
	nextTranscriptID int

	viewport               viewport.Model
	terminalHeight         int
	viewportMaxHeight      int
	renderer               transcriptRenderer
	focus                  focusArea
	viewMode               transcriptViewMode
	hasNewTranscriptOutput bool
	transcriptViewportText string

	// View-level cache. viewVersion is bumped by any Update branch that
	// changes visible state; View() also keys on cheap direct render inputs
	// such as spinner frame, terminal width, viewport, and input output.
	// Returning the cached string lets bubbletea's own diff detect no-ops.
	viewVersion      uint64
	cachedViewKey    viewCacheKey
	cachedViewOutput tea.View

	// Slash-command completion state. The query is tracked so selection resets
	// as soon as the input changes.
	slashCompletionQuery       string
	slashCompletionSelected    int
	slashCompletionWindowStart int

	panel *managementPanel

	// toolsExpanded shows every tool call of finished turns; ctrl+o toggles it.
	toolsExpanded bool

	// approvals holds command approval requests in arrival order; the first is shown.
	approvals []pendingApproval
}

// viewCacheKey is the tuple we key the View cache on. Equality across calls
// means nothing affecting the output has changed.
type viewCacheKey struct {
	elapsed         time.Duration
	version         uint64
	spinnerIdx      int
	width           int
	textInput       string
	cursorColumn    int
	terminalHeight  int
	active          bool
	waiting         bool
	quitting        bool
	status          string
	viewportContent string
	viewportWidth   int
	viewportHeight  int
	viewportYOffset int
	focus           focusArea
	viewMode        transcriptViewMode
	hasNewOutput    bool
}

// Messages flowing through tea.Update. Runtime events and outbound messages
// are pushed by a background pump goroutine via program.Send; the spinner
// ticker fires on its own cadence as a pure tea.Cmd chain.
type spinnerTickMsg struct{}

type runtimeEventMsg struct {
	ev runtime.Event
}

type submittedPrompt struct {
	input, display string
	shown          bool
	submittedAt    time.Time
}

type responseMsg struct {
	receipt            *bus.DeliveryReceipt
	chatID, sessionKey string
	submittedAt        time.Time
	stopReason         llm.StopReason
	toolMessage        bool
	content            string
	reasoning          string
	agentEventFinal    bool
	fallback           bool
}

// newInteractiveModel constructs the TUI model and subscribes to the
// dispatcher's runtime event stream for sessionKey.
func newInteractiveModel(dispatcher *appcore.Dispatcher, messageBus bus.MessageBus, sessionKey, chatID, banner string) *interactiveModel {
	ti := textinput.New()
	ti.Placeholder = "Type a message..."
	ti.SetVirtualCursor(false)
	ti.Focus()
	ti.Prompt = "> "
	vp := viewport.New(viewport.WithWidth(getTerminalWidth()), viewport.WithHeight(transcriptViewportHeight()))

	// Buffered so the runtime emission path doesn't stall on our select loop
	// during bursty streams.
	eventCh := make(chan runtime.Event, 512)
	m := &interactiveModel{
		textInput:         ti,
		dispatcher:        dispatcher,
		sessionKey:        sessionKey,
		chatID:            chatID,
		banner:            banner,
		done:              make(chan struct{}),
		runtimeEvents:     eventCh,
		outboundCh:        messageBus.ConsumeOutbound(),
		viewport:          vp,
		viewportMaxHeight: vp.Height(),
		renderer:          transcriptRenderer{},
		focus:             focusInput,
		viewMode:          transcriptViewNormal,
	}
	m.refreshTranscriptViewport()
	m.subscribeRuntimeEvents(sessionKey)
	return m
}

func (m *interactiveModel) subscribeRuntimeEvents(sessionKey string) {
	if m.dispatcher == nil {
		return
	}
	if m.unsubRuntime != nil {
		m.unsubRuntime()
		m.unsubRuntime = nil
	}
	if m.runtimeEvents == nil {
		m.runtimeEvents = make(chan runtime.Event, 512)
	}
	m.unsubRuntime = m.dispatcher.SubscribeRuntimeEvents(func(e runtime.Event) {
		if e.SessionID != sessionKey {
			return
		}
		select {
		case m.runtimeEvents <- e:
		default:
			// Event buffer full — drop to avoid blocking the emitter.
			// The UI can always fall back to the outbound final message.
		}
	})
}

// SetProgram installs the bubbletea program reference and starts the pump
// goroutine that forwards runtime events and outbound messages into the tea
// loop via program.Send.
func (m *interactiveModel) SetProgram(p *tea.Program) {
	m.program = p
	go m.pump()
}

// pump is the single consumer of runtimeEvents / outboundCh. It forwards each
// value to the tea program so Update can remain a pure state transition.
func (m *interactiveModel) pump() {
	for {
		select {
		case ev := <-m.runtimeEvents:
			if m.program != nil {
				m.program.Send(runtimeEventMsg{ev: ev})
			}
		case resp, ok := <-m.outboundCh:
			if !ok {
				return
			}
			if prompt, ok := resp.Metadata[bus.OutboundMetadataApproval].(appcore.ApprovalPrompt); ok {
				if m.program != nil {
					m.program.Send(approvalRequestMsg{sessionKey: resp.SessionKey, prompt: prompt})
				}
				continue
			}
			if m.program != nil {
				reason, _ := resp.Metadata["stop_reason"].(string)
				submitted, _ := resp.Metadata[bus.OutboundMetadataPromptTime].(time.Time)
				m.program.Send(responseMsg{receipt: resp.Receipt, stopReason: llm.StopReason(reason), submittedAt: submitted,
					chatID: resp.ChatID, sessionKey: resp.SessionKey, toolMessage: resp.Metadata[bus.OutboundMetadataToolMessage] == true,
					content:         resp.Content,
					reasoning:       resp.Reasoning,
					agentEventFinal: outboundFromAgentEventFinal(resp),
				})
			}
		case <-m.dispatcher.RestartRequested():
			m.program.Send(tea.Quit())
			return
		case <-m.done:
			return
		}
	}
}

// Init leaves the status timer idle until the first submission.
func (m *interactiveModel) Init() tea.Cmd {
	return nil
}

// shutdown releases the runtime subscription. Called on quit.
func (m *interactiveModel) shutdown() {
	if m.setCLIRoute != nil {
		m.setCLIRoute("", "")
		m.setCLIRoute = nil
	}
	if m.unsubRuntime != nil {
		m.unsubRuntime()
		m.unsubRuntime = nil
	}
	select {
	case <-m.done:
	default:
		close(m.done)
	}
}
