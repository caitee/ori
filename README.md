# Ori Go

A lightweight personal AI assistant framework rewritten in Go, inspired by the original [Python nanobot](https://github.com/HKUDS/nanobot).

## Features

- **Message delivery**: The CLI uses a local output queue. Telegram and Discord support outbound messages. The other channel adapters are scaffolding.
- **Multiple LLM Providers**: OpenAI, OpenRouter, Anthropic and named gateway connections
- **Tool System**: Extensible tool registry with built-in tools (shell, filesystem, web, message, cron, spawn, MCP)
- **Session Management**: JSONL-based persistent session storage
- **Cron Scheduling**: Schedule tasks with at/every/cron expressions
- **CLI & Gateway**: Full CLI with Cobra, gateway server for channel orchestration

## Architecture

Ori-go follows a four-layer agent design inspired by [pi-mono](https://github.com/OpenPipe/pi-mono): a pure-function `runtime` loop, a streaming `llm` provider abstraction, a `tool` registry with hook points, and an `app` container that wires everything to channels, cron, sessions, and subagents. See [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) for the full design.

```
ori-go/
├── cmd/
│   ├── ori/         # CLI entry (TUI + single-shot + onboard)
│   └── gateway/         # Gateway server (channels + health)
├── internal/
│   ├── runtime/         # Agent + loop + events + hooks (pi-mono core)
│   ├── llm/             # Streaming provider abstraction, registry and protocol clients
│   ├── tool/            # AgentTool interface + schema + registry
│   ├── app/             # Dispatcher, subagents, event translation
│   ├── bus/             # Inbound/outbound message bus
│   ├── channels/        # Telegram/Discord/Slack/... adapters
│   ├── tools/           # Stock AgentTool implementations
│   ├── session/         # JSONL session store
│   ├── cron/            # Cron service (injects via Dispatcher)
│   ├── skills/          # Always-on skill prompts
│   └── config/          # Configuration loading
└── Makefile             # build / test / lint
```

## Getting Started

### Prerequisites

- Go 1.24.2+

### Installation

```bash
git clone https://github.com/your-repo/ori-go.git
cd ori-go
make build
```

### Configuration

Open the configuration wizard in a terminal:

```bash
./ori onboard
```

Under **LLM Provider**, choose **New custom connection**, select Chat Completions,
Responses or Anthropic Messages, then enter the versioned API base URL, API key
(optional for local endpoints) and model ID. Choose **Save and Exit** to use it
with `ori agent`. OpenAI, OpenRouter and Anthropic are also available as presets.

The wizard can edit JSON or YAML configuration files. Changing a custom endpoint
clears its saved key, Responses storage and hosted tools. Re-enter the key for the
new endpoint. When changing a key on the same gateway, select **Same account**
to keep existing storage, hosted tools and protocol settings for a key rotation.
**Different account** clears them. Sessions keep portable conversation history
across key changes and start fresh provider-side reasoning and continuations.
Per-request headers can also select a tenant. When they change the effective
headers, Ori starts fresh replay state and omits connection-scoped hosted tools
and storage for that request.
To remove a preset's saved key, clear its key field and save. If `auto` selects
another connection as a result, Ori clears the previous model and protocol override.

Without a terminal, `ori onboard` creates the default config. Use
`ori onboard --wizard=false` for the same behavior in a terminal.

Ori keeps personal settings in `~/.ori/config.json` and personal MCP server
definitions in `~/.ori/mcp.json`. The CLI and gateway both default to
`~/.ori/workspace` for skills, sessions and cron data. Set `agents.workspace`
or pass `ori agent --workspace DIR` or `ori gateway --workspace DIR` to use a
project directory. If you previously ran the gateway from a project and kept
sessions there, set its workspace to that directory to continue using them.

The file tools resolve relative paths from the workspace and default to that directory.
To grant access to specific directories, set `tools.workspace.allowed_dirs` to the
complete list of allowed roots. Each directory must exist at startup. Relative
entries are resolved from the workspace. Use `"."` to include the workspace itself.
File tools follow relative symbolic links that stay within the selected root.

The shell tool is off unless `tools.exec.enabled` is `true`. Ori parses each
command and checks every program it runs, including commands after `;`, `&&` or
`|`, inside `$(...)`, behind `sudo`, `env`, `xargs` or `find -exec`, and inside
`sh -c` scripts.

- Read-only commands such as `ls`, `cat`, `grep` and `git status` run without asking.
- `tools.exec.allow` lists more commands that run without asking. A rule
  matches the leading words, so `"go test"` covers `go test ./...` but not `go build`.
- `tools.exec.deny` lists commands that never run. The second word of a rule
  is compared with the subcommand, so `"git push"` blocks `git -C repo push`
  but not `git commit -m push`.
- Ori asks before running anything else. Answer in the terminal, or reply
  `/allow`, `/allow session` or `/deny` in a chat channel. `/allow session`
  allows the same command, such as `make build`, for the rest of the conversation.
  Unanswered requests are denied after 10 minutes.
- Ori asks every time before high-risk commands, such as recursive deletes,
  `sudo`, forced pushes, `git reset --hard` or piping a download into a shell,
  even when an allow rule covers them. Commands like `rm` or `git push` whose
  arguments come from variables, `$(...)` or `xargs` count as high-risk too,
  because their final arguments are unknown until they run.

```json
{
  "tools": {
    "exec": {
      "enabled": true,
      "allow": ["go test", "make", "npm run"],
      "deny": ["git push"]
    }
  }
}
```

For a built-in provider, set `agents.provider` to `openai`, `openrouter` or
`anthropic`. Put credentials in
`providers.<name>.api_key`. OpenAI, OpenRouter and Anthropic also accept
`OPENAI_API_KEY`, `OPENROUTER_API_KEY` and `ANTHROPIC_API_KEY` respectively.
Set `api_base` to override the endpoint or `agents.model` to override the
provider's default model.

If your configuration used the former Azure OpenAI or MiniMax preset, choose
one of the three built-in providers or configure a named connection to an
endpoint that supports one of the protocols below. Update `agents.provider`
and `agents.model` for the connection you choose.

To use a gateway, configure a named connection in `~/.ori/config.json`. This
example uses a local Magpie instance. Set the model to an ID returned by its
`GET /v1/models` endpoint and supply the key for your instance.

```json
{
  "agents": {
    "provider": "magpie",
    "model": "codex/gpt-6.2-sol"
  },
  "providers": {
    "connections": {
      "magpie": {
        "api": "responses",
        "api_base": "http://127.0.0.1:3425/v1",
        "api_key": "your-gateway-key"
      }
    }
  }
}
```

| Connection protocol | Path appended to `api_base` |
| --- | --- |
| `chat` (OpenAI Chat Completions) | `/chat/completions` |
| `responses` (OpenAI Responses) | `/responses` |
| `anthropic` (Anthropic Messages) | `/messages` |

Set `agents.api` to override the connection's protocol for the selected model.
The same settings work with a direct provider. Use its versioned API base and
its model ID. A local endpoint without authentication can omit `api_key`.
Tool execution requires a model that supports function calling.

Existing `providers.openai`, `providers.openrouter` and `providers.anthropic`
settings also use the native streaming adapters. For example, direct OpenAI
Responses uses `agents.provider: "openai"`, `agents.api: "responses"` and
`OPENAI_API_KEY`. With `agents.provider` omitted or set to `auto`, Ori selects the first
registered provider in alphabetical order. Set the name explicitly to pin your choice.

### Responses sessions

Ori defaults to `store: false`. It saves replayable output items locally, including
reasoning, message phases, citations, refusals, search results and function calls.
A resumed session sends these items back in their original order. Ori executes
local functions by `call_id` and reports hosted search progress separately.
If a session ends before a tool result is saved, Ori reports its outcome as
unknown on resume. Web links and cited filenames appear with the final answer,
including when reopening the transcript.

Named connections under `providers.connections` also accept the following fields:

| Field | Effect for Responses requests |
|---|---|
| `responses_store: true` | Allows the endpoint to store responses. Ori can then use `previous_response_id` and send only new input, including after a restart. |
| `responses_web_search: true` | Offers the provider's hosted web search tool. |
| `responses_vector_store_ids: ["vs_…"]` | Offers hosted file search over these existing provider vector stores. |

Ori resends instructions on each call. If the history prefix changes, it can
replay local history. If the endpoint reports that a previous response expired,
Ori retries once with local history. Hosted tools require endpoint support.

### Skills

Ori looks for `SKILL.md` in the following order. The first skill with a given
name wins.

1. `<workspace>/skills/`
2. `<workspace>/.agents/skills/`
3. `~/.agents/skills/`
4. Skills embedded in Ori

A skill directory can be a symbolic link. To hide individual skills, put their
frontmatter names in `skills.disabled` in `config.json`, for example
`{"skills":{"disabled":["weather"]}}`. You can also toggle skills with
`/skills` in interactive chat.

### Chat channels

Set `channels.telegram.token` or `channels.discord.token` in your configuration to enable the corresponding adapter. The existing `TELEGRAM_BOT_TOKEN` and `DISCORD_BOT_TOKEN` environment variables serve as fallbacks. Telegram also accepts `channels.telegram.allow_from` for inbound access control.

### MCP Servers

Ori can load MCP server definitions from these files, in order:

- `~/.ori/mcp.json`
- `<workspace>/.ori/mcp.json`

The workspace file overrides the user file. You can also put the same shape
under `tools.mcp` in `~/.ori/config.json`; that inline config is applied last.

```json
{
  "settings": {
    "idleTimeout": 10,
    "directTools": false
  },
  "mcpServers": {
    "chrome-devtools": {
      "command": "npx",
      "args": ["-y", "chrome-devtools-mcp@latest"],
      "lifecycle": "lazy",
      "directTools": ["take_screenshot"]
    },
    "remote": {
      "url": "http://localhost:3845/mcp",
      "headers": { "Authorization": "Bearer ${MCP_TOKEN}" },
      "lifecycle": "keep-alive"
    }
  }
}
```

The built-in `mcp` tool is the low-token proxy for status, listing, searching,
describing, connecting, and calling MCP tools/resources/prompts. Servers are
lazy by default; `eager` and `keep-alive` connect during app startup. Metadata
is cached in `~/.ori/mcp-cache.json` and invalidated by a server config hash.

Direct MCP tools are optional. Set global `settings.directTools` or per-server
`directTools` to `true` or a list of remote tool names. Direct tools are built
from cached metadata, so newly added servers are first available through the
`mcp` proxy and direct tools appear after metadata has been refreshed.

See [docs/MCP.md](docs/MCP.md) for the full design, configuration, usage, and
troubleshooting guide. Current MCP support does not include OAuth flows,
host-specific config import, MCP UI/AppBridge, or sampling. In interactive
mode, `/mcp` opens a TUI panel for enabling/disabling servers and refreshing
metadata.

### Usage

After building with `make build`, the `ori` binary will be created in the current directory:

```bash
# Show status
./ori status

# Interactive chat
./ori agent

# Single message
./ori agent -m "Hello!"

# Start gateway
./ori gateway

# Initialize config
./ori onboard
```

## CLI Commands

| Command | Description |
|---------|-------------|
| `ori onboard` | Configure Ori interactively in a terminal, or create defaults in scripts |
| `ori onboard --wizard` | Interactive configuration wizard |
| `ori agent` | Run the agent |
| `ori gateway` | Start gateway server |
| `ori channels` | Manage channels |
| `ori status` | Show status |

## Development

See [`AGENTS.md`](AGENTS.md) for repository rules and migration boundaries.

```bash
# Build
make build

# Format Go files
make fmt

# Run repository checks
make check

# Test (with race detector)
make test

# Lint (go vet)
make lint

# Clean
make clean
```

## License

MIT
