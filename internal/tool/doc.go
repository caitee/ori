// Package tool defines the agent-runtime tool abstraction.
//
// AgentTool describes how the runtime presents and executes each tool.
//
//   - Label()            — human-readable UI label
//   - ExecutionMode()    — "" | "sequential" | "parallel" override per tool
//   - PrepareArguments() — tool-specific normalization before validation
//   - Execute(ctx, id, args, update) — streaming-capable execution
//
// Result carries content blocks (text / image) and structured details,
// plus a Terminate hint that can early-exit the agent loop.
//
// Registry keeps tools addressable by name and enforces schema validation.
// Built-in tools live in subpackages of internal/tool.
package tool
