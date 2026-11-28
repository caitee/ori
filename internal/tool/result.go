package tool

import (
	"encoding/json"

	"ori/internal/llm"
)

// Defaults retains the runtime execution mode and lets schema validation
// handle argument conversion for tools without custom normalization.
type Defaults struct{}

func (Defaults) ExecutionMode() ExecutionMode                                { return ExecutionDefault }
func (Defaults) PrepareArguments(raw map[string]any) (map[string]any, error) { return raw, nil }

// PlainTextResult returns text for the model and the caller.
func PlainTextResult(text string) *Result { return TextResult(text, text) }

// TextResult pairs model-visible text with structured details.
func TextResult(text string, details any) *Result {
	return &Result{
		Content: []llm.Content{llm.TextContent{Text: text}},
		Details: details,
	}
}

// JSONTextResult renders structured details as JSON for the model.
func JSONTextResult(v any) (*Result, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return TextResult(string(data), v), nil
}
