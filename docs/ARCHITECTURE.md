# Ori-go Architecture

Ori-go is a five-layer agent runtime inspired by [pi-mono](https://github.com/OpenPipe/pi-mono). The layers are ordered from lowest to highest dependency:

```
entry → app → runtime → llm / tool / bus
```

- `llm` and `bus` use the standard library. `tool` uses `llm` content and schema types.
- `runtime` composes `llm` and `tool` into an agent loop
- `app` wires everything to I/O (channels, cron, sessions, tool lifecycle)
- `entry` (`cmd/ori`, `cmd/gateway`) is the process boundary

```
┌──────────────────────────────────────────────────────────────────┐
│ entry                                                            │
│   cmd/ori  (CLI + TUI)     cmd/gateway  (HTTP + channels)   │
└──────────────┬─────────────────────────────┬────────────────────┘
               │                             │
               ▼                             ▼
┌──────────────────────────────────────────────────────────────────┐
│ internal/app                                                     │
│   App (shared infra: bus, sessions, registries, cron, channels)  │
│   Dispatcher (inbound routing + command table + sessions)        │
│   SubagentManager (spawns child runtime.Agent)                   │
└──────────────┬─────────────────────────────┬────────────────────┘
               │                             │
               ▼                             ▼
┌──────────────────────────────────────────────────────────────────┐
│ internal/runtime                                                 │
│   Agent (state + queues + lifecycle)                             │
│   runAgentLoop (pure fn: hooks + stream + tool execution)        │
│   Hooks (before/after, transform, shouldStop)                    │
│   Events (typed stream)                                          │
└───────┬──────────────┬──────────────────────────────────────────┘
        │              │
        ▼              ▼
┌───────────────┐  ┌──────────────────────────────────────────────┐
│ internal/llm  │  │ internal/tool                                │
│   Provider    │  │   AgentTool interface                        │
│   StreamFn    │  │   Registry                                   │
│   StreamEvent │  │   Argument validation                        │
│   Registry    │  │   Typed results and streaming updates        │
└───────────────┘  └──────────────────────────────────────────────┘

Implementations wired by app:
  internal/llm/protocol → internal/llm
  internal/tool/*       → internal/tool

Shared primitives (no runtime dependency):
┌──────────────────────────────────────────────────────────────────┐
│ internal/bus     MessageBus (inbound/outbound pub-sub)           │
│ internal/errors  Structured error types (Category/Code/Severity) │
└──────────────────────────────────────────────────────────────────┘
```

## Five Layers

### 0. `entry` — process boundary

`cmd/ori` and `cmd/gateway` are the only packages that contain `main()`. They:

- Parse flags and load `config.Config`
- Construct `app.App` and call `app.Start`
- Wire the TUI (ori) or HTTP server (gateway) to `app.Dispatcher`
- Subscribe to `runtime.Event` directly via `Dispatcher.SubscribeRuntimeEvents` for the TUI

Entry packages have **no business logic** — they are thin wiring only.

### 1. `internal/llm` — streaming provider abstraction

The app binds named connections to native clients in `internal/llm/protocol`. A connection owns its URL and credentials. `Model.API` selects the Chat Completions, Responses or Anthropic Messages wire format for each run. Protocol clients translate HTTP/SSE and message history into the common stream contract. The protocol package uses shared `internal/errors` codes for terminal failures. A stream event carries the cause for callers and text for transcripts. The runtime only sees that contract.

协议适配器、MCP 和会话存储共用仅依赖标准库的 `internal/jsonutil` 解码动态 JSON，保留工具参数中的数字原文。工具按参数 schema 转换数值。

Pi-mono equivalent: `packages/ai/src/types.ts`, `stream.ts`, `api-registry.ts`.

- `Model{ID, Provider, API, Reasoning, MaxTokens, ContextWindow, Cost}` — what to call
- `Context{SystemPrompt, Messages, Tools}` — what to send
- `Message` is a sealed interface (`UserMessage` | `AssistantMessage` | `ToolResultMessage`), backed by `Content` blocks (`TextContent` | `ImageContent` | `ThinkingContent` | `ToolCallContent`)
- `StreamEvent{Kind, ...}` with `Kind` ∈ `start | text_start | text_delta | text_end | thinking_* | toolcall_* | done | error` — one `text_*` or `toolcall_*` region per content block within a single stream
- `StreamFn = func(ctx, model, ctx, opts) <-chan StreamEvent` — the one function every provider must satisfy
- `Registry.Register(name, provider, sourceID)` stores an `llm.Provider` under its connection name. `StreamFnFor(name)` gives the runtime a stream function that looks up the current provider on each request.
- `UnregisterSource(sourceID)` removes the connections registered by that source.

The `internal/llm` package imports only the standard library. Both the runtime and the protocol clients depend on its types.

Responses continuation data belongs to the protocol adapter. The runtime and session
store carry the response ID, opaque provider state and incomplete reason alongside
the normalized assistant content. Only a completed local function call enters the
runtime tool batch. Hosted search updates travel through stream events. Incomplete
responses retain their partial text and leave queued messages for a later run.

### 2. `internal/tool` — tool registry + hook surface

Pi-mono equivalent: `packages/agent/src/types.ts:AgentTool` and `agent-loop.ts` execution paths.

```go
type AgentTool interface {
    Name() string
    Label() string                         // human-friendly display
    Description() string
    Parameters() map[string]any            // JSON schema
    ExecutionMode() ExecutionMode          // "" | sequential | parallel
    PrepareArguments(raw map[string]any) (map[string]any, error)
    Execute(ctx context.Context, callID string, args map[string]any, update UpdateFn) (*Result, error)
}
```

- `schema.go` — JSON Schema argument conversion and validation, including nullable objects and exact numeric bounds
- `registry.go` — concurrent-safe `Register / Unregister / ReplaceMatching / Get / Has / All / Definitions`
- 工具可以覆盖 agent 的默认执行模式。连续的并行调用可以同时运行，串行调用会等待前一组结束。结果按模型发出调用的顺序返回。
- The stock file, web, cron, message, shell, spawn and MCP tools implement `tool.AgentTool` directly. The registry and runtime both call `tool.PrepareCallArguments` before execution.
- `Result.Content` carries typed blocks into the next model request and session history. `read_file` returns image bytes as base64 in `llm.ImageContent` with their MIME type. Responses and Anthropic embed the image in the tool result. Chat Completions attaches images in a user-role message after the corresponding batch of tool replies.
- `Result.Terminate = true` ends automatic tool iteration when all results in a batch request termination

### 3. `internal/runtime` — the agent loop

Pi-mono equivalent: `packages/agent/src/agent.ts` (Agent object) + `agent-loop.ts` (low-level loop).

**Key split**: state/lifecycle vs. pure loop.

- `Agent` (`agent.go`) — owns `AgentState`, listeners, `PendingMessageQueue` (for steering and follow-up), and the active run's cancel func. Methods: `Prompt / Continue / Steer / FollowUp / Abort / WaitForIdle / Subscribe / Reset`.
- `runAgentLoop` (`loop.go`) — pure function. Takes config (including hooks and stream fn), emits `Event` values on an `EventSink`. The loop structure is:

  ```
  agent_start
    ├─ for each turn until stop:
    │    ├─ turn_start
    │    ├─ transformContext(messages)           // hook
    │    ├─ convertToLLM(messages)               // hook
    │    ├─ stream LLM → emit message_update deltas
    │    ├─ message_end (assistant)
    │    ├─ prepare and validate the batch, then run beforeToolCall for each valid call
    │    ├─ execute the prepared batch (sequential or parallel):
    │    │    ├─ tool_execution_start
    │    │    ├─ tool.Execute (can emit tool_execution_update), then afterToolCall
    │    │    └─ tool_execution_end
    │    ├─ publish tool results in call order
    │    ├─ turn_end
    │    ├─ check stop hook, tool termination and tool-round limit
    │    ├─ consume steering before the next model call
    │    └─ consume follow-up only when the run would otherwise finish
  agent_end
  ```

- A positive `agents.context_window_tokens` budgets every model request after context transformation. The runtime estimates input size from the system prompt, schemas and messages, and reserves the configured output limit. With no output limit it reserves a quarter of the window, up to 4096 tokens. It drops older turns first and can drop older complete tool batches from the current turn. The latest user input and latest tool batch stay together. If those alone exceed the budget, the caller gets `runtime.context_overflow`. The session retains its full transcript. Token and image costs are estimates across providers.
- `MaxToolIterations` counts batches per run. A positive limit stops further model calls after the last allowed batch. A run that still requests tools returns `runtime.tool_iteration_limit`. Nonpositive values leave the run unlimited.
- `events.go` — `Event` value + typed accessors (`.TurnEnd()`, `.ToolEnd()`, …)
- `queue.go` — `PendingMessageQueue` with two drain modes (`QueueModeAll` vs `QueueModeOneAtATime`), matching pi-mono's `drainPendingMessages`
- `hooks/hooks.go` — reusable hook factories: `ChainBefore`, `ChainAfter`, `Logging`, `AllowList`, `DenyList`, `Redact`

`runtime` depends on `llm`, `tool`, `errors`, and the standard library.

### 4. `internal/app` — wiring

Ori 的框架提示词统一在 `internal/prompts/prompts.yaml` 维护，其中 `skills` 段定义技能发现和调用模板。每个内置技能的元数据和正文都在 `internal/skills/builtin/<name>/SKILL.md` 维护。提示词和内置技能随 Go 二进制嵌入，修改后重新构建并重启生效。工具描述、参数说明、调用示例和结果提示由各工具实现维护。`internal/prompts` 只依赖标准库和 YAML 解码器。app 组装工作区、技能和系统提示，并通过 runtime 的上下文钩子附加每条用户消息原有的时间。外部技能、工作区文件和 MCP 返回的内容都作为数据传入。

- `App` holds shared infra: `bus.MessageBus`, `session.SessionStore`, `tool.Registry`, `llm.Registry`, `channels.Manager`, `cron.CronService`.
- The stock `read_skill` tool in `internal/skills` implements the `internal/tool` contract and returns `internal/llm` text content. It shares the app's skill loader with the prompt builder and slash commands, including embedded skills and visibility settings.
- `Dispatcher` keeps an agent per session. Interactive input from the same conversation steers the active agent at the next model boundary. Direct calls and background completions wait their turn. Explicit stop and reset commands cancel work. An idle agent expires 30 minutes after its run finishes. After expiration, a transcript change by another instance, a reset, or a settings change, the next turn rebuilds the agent from the stored history.
- Foreground and child agents read one immutable `AgentSettings` through an atomic pointer. A configuration change replaces the whole snapshot. A running prompt finishes with the settings it started with.
- The session package owns typed content blocks, the JSONL codec and tool-call replay. The store appends each message to disk and loads independent transcript snapshots on demand. JSONL filenames use the SHA-256 digest of the full session key. The original key is stored in the metadata row.
- `defaults.go` constructs protocol clients, tool families, filesystem roots, MCP and configured channels directly. Channel fields come from `channels.<name>`; the existing channel environment variables supply missing credentials.
- The shell tool runs every command through `shell.PolicyHook`. `shell.Policy` parses the command with `mvdan.cc/sh` and checks every invocation against the deny rules, the high-risk list, the allow rules and the read-only list. When approval is needed, `CommandApprovals` publishes an outbound message to the originating conversation with an `ApprovalPrompt` in `bus.OutboundMetadataApproval`. The TUI and `ori agent -m` answer through `CommandApprovals.Resolve`. The built-in Discord adapter supports outgoing messages only. A custom adapter with inbound support can submit `/allow`, `/allow session` or `/deny` to the dispatcher. Rules approved for a session last until the session is reset.
- The message tool invokes the selected channel adapter. Discord sends HTTP requests, and the CLI uses its local output queue. Unsupported adapters return an error. Reminders capture the invoking chat and session key, including custom conversation keys.
- `SubagentManager` spawns **child** `runtime.Agent` instances with a fresh snapshot of the tool registry for each task. Children exclude `spawn` and enforce the resulting tool names with an `AllowList` hook. The manager publishes the final assistant text back to the parent session as a background message addressed to the original channel and chat. Completion waits for the foreground turn. Children run under the application context until completion, session stop, or shutdown.

共享工作区中的前台对话、提醒和会话重置使用同一把会话文件锁。取得锁后，调度器重新核对任务和接收账号。每个实例最多同时处理 8 个会话，同一会话每次只处理一条到期提醒。不同实例按本次到期记录加锁，避免同时投递同一条提醒。

提醒首次调用模型失败时，失败原因和重试时间保存在任务记录里。首次执行工具前，调度器保存中断提示并提交本轮对话历史。纯文本回复与本次到期标识一起写入历史，重启后可直接恢复回复。工具可能已执行而总结中断时，发送保存的中断提示。主动停止会结束本次执行，周期提醒保留下次计划。

CLI 在目标会话显示提醒后确认，Discord 在对应机器人发送成功后确认。确认先写入本次提醒的回执，再并入任务记录。若进程在接收方接受消息和本地回执写入之间崩溃，提醒可能重复送达。临时投递错误按退避时间重试，永久拒绝会停用任务并保留可查询的失败原因。缺少账号归属的旧 Discord 提醒需要在原账号重新创建。

`/restart` 由入口处理。Dispatcher 回复发起命令的聊天后发出重启信号，入口等待通道、调度器和工具停止后，再通过仅供进程入口使用的 `internal/process.Restart` 启动新实例。单次命令 `ori agent -m /restart` 直接结束，以免重新提交输入。

## Shared Primitives

### `internal/bus` — message pub-sub

`MessageBus` is the inbound/outbound pub-sub surface used by channels, cron, the CLI, and the dispatcher. It is **not** used for runtime agent events — those flow through `Dispatcher.SubscribeRuntimeEvents`.

```go
type MessageBus interface {
    PublishInbound(msg InboundMessage)
    PublishOutbound(msg OutboundMessage)
    SendInbound(ctx context.Context, msg InboundMessage) error
    SendOutbound(ctx context.Context, msg OutboundMessage) error
    ConsumeInbound() <-chan InboundMessage
    ConsumeOutbound() <-chan OutboundMessage
    Close()
}
```

`bus` has no dependencies on `runtime`, `app`, or any other internal package.

### `internal/errors` — structured error types

All subsystems use `internal/errors` to produce and inspect structured errors. This replaces ad-hoc `fmt.Errorf` strings with typed, inspectable values.

```go
type Error struct {
    Category    Category    // "provider" | "tool" | "runtime" | "config"
    Severity    Severity    // "info" | "warning" | "error"
    Code        Code        // e.g. "provider.api_key_missing"
    Message     string
    Cause       error
    Context     map[string]any
    Recoverable bool
}
```

Defined error codes:

| Code | Category | Meaning |
|---|---|---|
| `provider.api_key_missing` | provider | API key not configured |
| `provider.request_failed` | provider | LLM call failed |
| `tool.execution_timeout` | tool | Tool exceeded time limit |
| `tool.not_found` | tool | Tool name not in registry |
| `runtime.context_overflow` | runtime | Message history too long |
| `runtime.internal_error` | runtime | Unexpected runtime failure |
| `config.invalid` | config | Config value fails validation |
| `config.missing_value` | config | Required config key absent |

Helper predicates (`IsContextOverflow`, `IsAPIKeyMissing`, `IsToolExecutionTimeout`) use `errors.As` to unwrap structured errors from any depth in the chain.

`runtime/errors.go` provides mapping helpers (`mapProviderError`, `mapRuntimeError`, `mapGetAPIKeyError`) that convert raw errors from providers and the loop into structured `*errors.Error` values before they surface as `runtime.Event` error payloads.

## Conversation flow

1. A channel publishes an inbound message with its session key. The dispatcher handles slash commands or passes the input to the session agent.
2. The runtime streams the model response and executes requested tools. The session store appends each completed user, assistant and tool message. The TUI receives runtime events directly.
3. The dispatcher delivers the final reply to the originating channel. 子任务完成后通过入站队列通知父会话。到期提醒直接等待目标会话，准备并保存回复，再交给 CLI 或通道投递。调度器收到确认后更新任务记录。

## Extending

- To add a provider, implement `llm.Provider.Stream` and register it with `llm.Registry.Register(connectionName, provider, sourceID)`. A named connection using an existing protocol can use the stock protocol client.
- To add a tool, implement `tool.AgentTool` and register it with `app.ToolRegistry.Register`.
- **Add a hook**: write a `runtime.BeforeToolCall` / `AfterToolCall` / `TransformContext` / `ShouldStopAfter` function, pass it via `runtime.Options`. Chain multiple with `hooks.ChainBefore` / `hooks.ChainAfter`.
- **Add a channel**: implement `channels.Channel`, register in `channels.Manager`. It will receive outbound messages and can publish inbound ones via `bus.PublishInbound`.

## Migration boundaries

- Add provider wire formats to `internal/llm/protocol`. Keep shared streaming types and the connection registry in `internal/llm`.
- Keep the tool contract, schema validation and registry in `internal/tool`. Implement stock tools in the `fs`, `web`, `shell`, `cron`, `message`, `mcp` and `spawn` subpackages of `internal/tool`.
- `internal/runtime` should not absorb provider-specific or tool-specific branching. Express those differences through stream adapters, tool implementations, and hooks.

## Why this structure

- **Testability**: `runAgentLoop` is a pure function — tests construct an `EventSink`, a fake `StreamFn`, fake tools, and assert on the event stream. No process state, no I/O.
- **Extensibility**: hooks are the only extension points that touch the loop. Adding memory, logging, rate limiting, or tool filtering is a single function, not a patch to the loop.
- **Provider parity**: every LLM looks the same to the runtime — a `StreamFn` emitting `StreamEvent`. Provider quirks (Anthropic's `content_block_start` cadence) live in provider code, not the loop.
- **Session safety**: each session owns an agent and serializes changes to its transcript. Concurrent sessions never share mutable agent state.
- **Structured errors**: all subsystems produce `*errors.Error` values with a `Category`, `Code`, and `Recoverable` flag. Callers can inspect errors without string matching, and the loop surfaces them as typed `runtime.Event` payloads rather than opaque strings.
