package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"ori/internal/llm"
	"ori/internal/tool"
)

type preparedToolCall struct {
	call llm.ToolCallContent
	tool tool.AgentTool
	args map[string]any
	err  error
}

// Prepare every call (including before hooks) before starting any tools.
// Workers write separate result slots to retain the model's call order.
func executeToolBatch(ctx context.Context, assistant llm.AssistantMessage, cfg loopConfig) []llm.ToolResultMessage {
	var calls []preparedToolCall
	for _, block := range assistant.Content {
		if call, ok := block.(llm.ToolCallContent); ok {
			calls = append(calls, prepareToolCall(ctx, assistant, call, cfg))
		}
	}
	results := make([]llm.ToolResultMessage, len(calls))
	var workers sync.WaitGroup
	for i, call := range calls {
		mode := cfg.toolExecution
		if call.tool != nil {
			mode = cmp.Or(call.tool.ExecutionMode(), mode)
		}
		if mode == tool.ExecutionParallel {
			workers.Add(1)
			go func() {
				defer workers.Done()
				results[i] = call.execute(ctx, assistant, cfg)
			}()
		} else {
			workers.Wait()
			results[i] = call.execute(ctx, assistant, cfg)
		}
	}
	workers.Wait()
	return results
}

func prepareToolCall(ctx context.Context, assistant llm.AssistantMessage, call llm.ToolCallContent, cfg loopConfig) preparedToolCall {
	p := preparedToolCall{call: call, tool: cfg.toolIndex[call.Name]}
	if p.tool == nil {
		p.err = fmt.Errorf("tool not found: %s", call.Name)
		return p
	}
	p.args, p.err = tool.PrepareCallArguments(p.tool, call.Arguments)
	if p.err != nil || cfg.beforeToolCall == nil {
		return p
	}
	decision, err := cfg.beforeToolCall(ctx, BeforeToolCallContext{Assistant: assistant, ToolCall: call, Args: p.args})
	if err != nil {
		p.err = fmt.Errorf("beforeToolCall error: %w", err)
	} else if decision != nil && decision.Block {
		p.err = errors.New(cmp.Or(decision.Reason, "tool call blocked"))
	}
	return p
}

func (p preparedToolCall) execute(ctx context.Context, assistant llm.AssistantMessage, cfg loopConfig) llm.ToolResultMessage {
	cfg.emit(Event{Kind: EventToolExecutionStart, Timestamp: time.Now(), Data: ToolStartData{
		ToolCallID: p.call.ID, ToolName: p.call.Name, Args: p.args,
	}})
	var result *tool.Result
	err := p.err
	if err == nil {
		result, err = p.tool.Execute(ctx, p.call.ID, p.args, func(partial tool.Result) {
			cfg.emit(Event{Kind: EventToolExecUpdate, Timestamp: time.Now(), Data: ToolUpdateData{
				ToolCallID: p.call.ID, ToolName: p.call.Name, Args: p.args, Partial: partial,
			}})
		})
	}

	msg := llm.ToolResultMessage{ToolCallID: p.call.ID, ToolName: p.call.Name, Timestamp: time.Now(), IsError: err != nil}
	if err != nil {
		msg.Content = []llm.Content{llm.TextContent{Text: err.Error()}}
	} else if result != nil {
		msg.Content, msg.Details, msg.Terminate = result.Content, result.Details, result.Terminate
	}
	if p.err == nil && cfg.afterToolCall != nil {
		override, hookErr := cfg.afterToolCall(ctx, AfterToolCallContext{
			Assistant: assistant, ToolCall: p.call, Args: p.args, IsError: msg.IsError,
			Result: &tool.Result{Content: msg.Content, Details: msg.Details, Terminate: msg.Terminate},
		})
		if hookErr == nil && override != nil {
			if override.Content != nil {
				msg.Content = override.Content
			}
			if override.Details != nil {
				msg.Details = override.Details
			}
			if override.IsError != nil {
				msg.IsError = *override.IsError
			}
			if override.Terminate != nil {
				msg.Terminate = *override.Terminate
			}
		}
	}
	cfg.emit(Event{Kind: EventToolExecutionEnd, Timestamp: time.Now(), Data: ToolEndData{
		ToolCallID: p.call.ID, ToolName: p.call.Name, Result: msg.Content, IsError: msg.IsError,
	}})
	return msg
}
