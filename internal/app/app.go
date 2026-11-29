package app

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ori/internal/bus"
	"ori/internal/channels"
	"ori/internal/config"
	"ori/internal/cron"
	"ori/internal/llm"
	"ori/internal/llm/protocol"
	"ori/internal/runtime"
	"ori/internal/session"
	"ori/internal/skills"
	"ori/internal/tool"
	"ori/internal/tool/fs"
	"ori/internal/tool/mcp"
	"ori/internal/tool/spawn"
)

// App is the top-level container. It owns shared infrastructure
// (bus / session / registries / channels / cron) and the Dispatcher that
// wraps the new runtime.Agent.
type App struct {
	Config *config.Config
	Bus    bus.MessageBus

	SessionStore session.SessionStore
	SkillLoader  *skills.SkillLoader
	ToolRegistry tool.Registry
	LLMRegistry  *llm.Registry
	Management   *ManagementService
	MCPManager   *mcp.MCPManager
	Approvals    *CommandApprovals

	ChannelManager *channels.Manager
	CronService    *cron.CronService
	files          *fs.Filesystem

	Dispatcher *Dispatcher
	Subagents  *SubagentManager

	ctx            context.Context
	cancel         context.CancelFunc
	dispatcherDone chan struct{}
}

// New constructs the configured registries, tools and channel adapters.
func New(cfg *config.Config) (*App, error) {
	ctx, cancel := context.WithCancel(context.Background())

	messageBus := bus.New(100)

	if err := cfg.ResolveWorkspace(); err != nil {
		cancel()
		return nil, err
	}
	workspace := cfg.Agents.Workspace
	sessionDir := filepath.Join(workspace, "sessions")
	sessionStore, err := session.NewFileSessionStore(sessionDir)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create session store: %w", err)
	}

	cronJobsFile := filepath.Join(workspace, "data", "cron", "jobs.json")
	cronService := cron.NewCronService(cronJobsFile, func(ctx context.Context, job *cron.CronJob) error {
		slog.Info("cron job executing", "name", job.Name)
		msg := bus.InboundMessage{
			Channel:    job.Payload.Channel,
			ChatID:     job.Payload.To,
			Content:    job.Payload.Message,
			SessionKey: cmp.Or(job.Payload.SessionKey, fmt.Sprintf("%s:%s", job.Payload.Channel, job.Payload.To)),
			Background: true,
		}
		return messageBus.SendInbound(ctx, msg)
	})

	a := &App{
		Config:         cfg,
		Bus:            messageBus,
		SessionStore:   sessionStore,
		SkillLoader:    skills.NewSkillLoader(filepath.Join(workspace, "skills"), ""),
		ToolRegistry:   tool.NewRegistry(),
		LLMRegistry:    llm.NewRegistry(),
		ChannelManager: channels.NewManager(messageBus),
		CronService:    cronService,
		ctx:            ctx,
		cancel:         cancel,
	}
	a.SkillLoader.SetDisabled(cfg.Skills.Disabled)
	a.Approvals = NewCommandApprovals(a.deliverReply, DefaultApprovalTimeout)

	if err := a.configureDefaults(); err != nil {
		a.closeTools()
		cancel()
		return nil, err
	}
	return a, nil
}

// Start connects MCP servers, builds the dispatcher, wires the subagent
// manager, starts channels / cron, and begins consuming inbound messages.
func (a *App) Start(ctx context.Context) (err error) {
	if err := a.MCPManager.Start(ctx); err != nil {
		a.closeTools()
		return err
	}
	defer func() {
		if err != nil {
			a.closeTools()
		}
	}()
	model, err := a.configuredModel(a.Config.Agents)
	if err != nil {
		return err
	}

	workspace := a.Config.Agents.Workspace

	// Stop() and the caller of Start both own the application lifetime.
	runCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(a.ctx, cancel)
	a.Management = NewManagementService(ManagementOptions{
		Config:          a.Config,
		PrepareHotApply: a.prepareHotConfig,
		SkillLoader:     a.SkillLoader,
		SessionStore:    a.SessionStore,
		MCPManager:      a.MCPManager,
		ToolRegistry:    a.ToolRegistry,
	})
	a.Dispatcher = NewDispatcher(DispatcherOptions{
		Deliver:      a.deliverReply,
		Settings:     a.agentSettings(a.Config.Agents, model),
		Bus:          a.Bus,
		SessionStore: a.SessionStore,
		ToolRegistry: a.ToolRegistry,
		SkillLoader:  a.SkillLoader,
		Management:   a.Management,
		MCPManager:   a.MCPManager,
		Approvals:    a.Approvals,
	})
	a.Subagents = NewSubagentManager(runCtx, &a.Dispatcher.settings, a.ToolRegistry, workspace, a.Bus)
	a.Dispatcher.subagents = a.Subagents
	a.ToolRegistry.Register(spawn.NewSpawnTool(a.Subagents.Spawn))

	if err := a.CronService.Start(runCtx); err != nil {
		stop()
		cancel()
		return fmt.Errorf("start cron: %w", err)
	}
	if err := a.ChannelManager.StartAll(runCtx); err != nil {
		slog.Error("failed to start channels", "error", err)
	}

	a.dispatcherDone = make(chan struct{})
	go func() {
		defer close(a.dispatcherDone)
		defer stop()
		defer cancel()
		if err := a.Dispatcher.Run(runCtx); err != nil && err != context.Canceled {
			slog.Error("dispatcher error", "error", err)
		}
	}()

	slog.Info("ori application started", "provider", model.Provider, "api", model.API, "model", model.ID)
	return nil
}

// deliverReply also supports local consumers that use a custom bus channel.
func (a *App) deliverReply(ctx context.Context, msg bus.OutboundMessage) error {
	if a.ChannelManager.Get(msg.Channel) != nil {
		return a.ChannelManager.Send(ctx, msg)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return a.Bus.SendOutbound(ctx, msg)
}

func (a *App) prepareHotConfig(settings config.AgentDefaults) (func(), error) {
	model, err := a.configuredModel(settings)
	if err != nil {
		return nil, err
	}
	return func() {
		next := a.agentSettings(settings, model)
		a.Dispatcher.settings.Store(&next)
	}, nil
}

func (a *App) agentSettings(s config.AgentDefaults, model llm.Model) AgentSettings {
	return AgentSettings{
		Model:             model,
		StreamFn:          a.LLMRegistry.StreamFnFor(model.Provider),
		SystemPrompt:      buildSystemPrompt(s.Workspace, a.SkillLoader),
		EnableReasoning:   s.EnableReasoning,
		ReasoningEffort:   s.ReasoningEffort,
		Temperature:       s.Temperature,
		MaxTokens:         s.MaxTokens,
		MaxToolIterations: s.MaxToolIterations,
		TransformContext:  runtime.RuntimeContextTransform(runtime.RuntimeContext{}),
	}
}

func (a *App) configuredModel(settings config.AgentDefaults) (llm.Model, error) {
	name, err := a.defaultProviderName(settings.Provider)
	if err != nil {
		return llm.Model{}, err
	}
	p, err := a.LLMRegistry.Get(name)
	if err != nil {
		return llm.Model{}, err
	}
	id, err := settings.ModelFor(name, a.Config.Providers)
	if err != nil {
		return llm.Model{}, err
	}
	api := settings.API
	if client, ok := p.(*protocol.Client); ok {
		if api == "" {
			api = client.API()
		}
		if !protocol.Supported(api) {
			return llm.Model{}, fmt.Errorf("unsupported model protocol %q", api)
		}
	} else if api != "" {
		return llm.Model{}, fmt.Errorf("provider %q does not accept a protocol override", name)
	}
	return llm.Model{
		ID: id, Name: id, API: api, Provider: name,
		Reasoning: settings.EnableReasoning, ContextWindow: settings.ContextWindowTokens, MaxTokens: settings.MaxTokens,
	}, nil
}

func buildSystemPrompt(workspace string, loader *skills.SkillLoader) string {
	builder := runtime.NewSystemPromptBuilder(workspace)
	if loader != nil {
		builder.Fragments = append(builder.Fragments,
			runtime.PromptFragmentFunc(loader.BuildSkillsSummary),
			runtime.PromptFragmentFunc(func() string {
				content := strings.TrimSpace(loader.LoadSkillsForContext(loader.GetAlwaysSkills()))
				if content == "" {
					return ""
				}
				return "## Always-On Skills\n\n" + content
			}),
		)
	}
	return builder.Build()
}

// Stop performs graceful shutdown.
func (a *App) Stop() error {
	slog.Info("stopping ori application")
	a.cancel()
	a.ChannelManager.StopAll()
	a.CronService.Stop()
	if a.Subagents != nil {
		a.Subagents.Stop()
	}
	if a.dispatcherDone != nil {
		<-a.dispatcherDone
	}
	a.Bus.Close()
	a.closeTools()
	slog.Info("ori application stopped")
	return nil
}

// defaultProviderName resolves the configured provider, falling back to the
// first registered provider when set to "auto" or empty.
func (a *App) defaultProviderName(name string) (string, error) {
	if name != "" && name != "auto" {
		// Viper folds map keys to lowercase, but preserves the selector's value.
		if canonical := strings.ToLower(name); canonical != name {
			if _, ok := a.Config.Providers.Connections[canonical]; ok {
				return canonical, nil
			}
		}
		return name, nil
	}
	names := a.LLMRegistry.List()
	if len(names) == 0 {
		return "", fmt.Errorf("no providers registered")
	}
	return slices.Min(names), nil
}

func (a *App) closeTools() {
	if a.MCPManager != nil {
		if err := a.MCPManager.Close(); err != nil {
			slog.Warn("closing MCP", "error", err)
		}
	}
	if a.files != nil {
		a.files.Close()
		a.files = nil
	}
}

// Context returns the App-level cancellable context.
func (a *App) Context() context.Context { return a.ctx }

// Done is the App-level shutdown signal.
func (a *App) Done() <-chan struct{} { return a.ctx.Done() }
