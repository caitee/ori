package tool

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"

	"ori/internal/llm"
)

// Registry keeps AgentTool implementations addressable by name.
type Registry interface {
	Register(t AgentTool)
	Unregister(name string)
	// ReplaceMatching atomically removes the selected tools and registers replacements.
	ReplaceMatching(match func(AgentTool) bool, replacements []AgentTool)
	Get(name string) (AgentTool, bool)
	Has(name string) bool
	All() []AgentTool
	Definitions() []llm.Tool
	// Execute validates args and dispatches to the named tool. It does NOT
	// emit agent events — the runtime loop drives those.
	Execute(ctx context.Context, name, callID string, args map[string]any, update UpdateFn) (*Result, error)
}

type registry struct {
	mu    sync.RWMutex
	tools map[string]AgentTool
}

// NewRegistry returns a concurrency-safe Registry.
func NewRegistry() Registry {
	return &registry{tools: map[string]AgentTool{}}
}

func (r *registry) Register(t AgentTool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name()] = t
}

func (r *registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
}

func (r *registry) ReplaceMatching(match func(AgentTool) bool, replacements []AgentTool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.tools, func(_ string, t AgentTool) bool { return match(t) })
	for _, t := range replacements {
		r.tools[t.Name()] = t
	}
}

func (r *registry) Get(name string) (AgentTool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

func (r *registry) Has(name string) bool {
	_, ok := r.Get(name)
	return ok
}

func (r *registry) All() []AgentTool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]AgentTool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	return out
}

func (r *registry) Definitions() []llm.Tool {
	// A tool can consult its manager while building a schema. Take the tool
	// snapshot before calling it so publishers can replace tools concurrently.
	tools := r.All()
	out := make([]llm.Tool, 0, len(tools))
	for _, t := range tools {
		out = append(out, Definition(t))
	}
	return out
}

func (r *registry) Execute(
	ctx context.Context, name, callID string, args map[string]any, update UpdateFn,
) (*Result, error) {
	t, ok := r.Get(name)
	if !ok {
		return nil, fmt.Errorf("tool not found: %s", name)
	}
	prepared, err := PrepareCallArguments(t, args)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return t.Execute(ctx, callID, prepared, update)
}

// PrepareCallArguments applies tool-specific normalization, then casts and
// validates the resulting arguments before hooks or execution can observe them.
func PrepareCallArguments(t AgentTool, raw map[string]any) (map[string]any, error) {
	prepared, err := t.PrepareArguments(raw)
	if err != nil {
		return nil, err
	}
	schema := t.Parameters()
	prepared = CastParams(prepared, schema)
	if issues := ValidateParams(prepared, schema); len(issues) != 0 {
		return nil, fmt.Errorf("validation failed: %s", strings.Join(issues, "; "))
	}
	return prepared, nil
}
