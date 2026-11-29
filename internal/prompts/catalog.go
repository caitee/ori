// Package prompts owns the framework prompts shipped with Ori.
package prompts

import (
	_ "embed"
	"fmt"
	"io"
	"reflect"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

//go:embed prompts.yaml
var source string

var builtin = mustLoad(source)

// System describes the host and workspace for the main agent.
type System struct{ Runtime, Workspace, Platform string }

// WorkspaceFile contains a workspace instruction file as literal text.
type WorkspaceFile struct{ Name, Content string }

// Route identifies the channel and chat of a turn.
type Route struct{ Channel, ChatID string }

// Report contains the child task outcome delivered to the parent.
type Report struct {
	Label, Task, Result string
	Failed              bool
}

// Invocation supplies a skill body and its reference directory.
type Invocation struct{ Name, Location, Directory, Body string }

type agentText struct {
	System        message[System]
	Windows       string
	POSIX         string
	WorkspaceFile message[WorkspaceFile] `yaml:"workspace_file"`
}
type contextText struct {
	Turn  message[string]
	Route message[Route]
}
type subagentText struct {
	System message[string]
	Report message[Report]
}
type skillText struct {
	Available     message[string]
	AlwaysOn      message[string] `yaml:"always_on"`
	Invocation    message[Invocation]
	UserArguments message[string] `yaml:"user_arguments"`
}

type catalog struct {
	Agent    agentText
	Context  contextText
	Subagent subagentText
	Skills   skillText
}

// Agent returns text for the main system prompt.
func Agent() agentText { return builtin.Agent }

// Context returns text attached to messages sent to the model.
func Context() contextText { return builtin.Context }

// Subagent returns the child agent's instructions and result templates.
func Subagent() subagentText { return builtin.Subagent }

// Skills returns the templates for model-facing skill discovery and invocation.
func Skills() skillText { return builtin.Skills }

type message[T any] struct {
	source   string
	compiled *template.Template
}

func (m *message[T]) UnmarshalYAML(n *yaml.Node) error { return n.Decode(&m.source) }

func (m *message[T]) prepare(path string) error {
	if strings.TrimSpace(m.source) == "" {
		return fmt.Errorf("%s: missing template", path)
	}
	t, err := template.New(path).Option("missingkey=error").Parse(m.source)
	if err != nil {
		return err
	}
	var data T
	if err := t.Execute(io.Discard, data); err != nil {
		return err
	}
	m.compiled = t
	return nil
}

// Render substitutes the supplied data once. Embedded templates are compiled at startup.
func (m message[T]) Render(data T) string {
	var out strings.Builder
	if err := m.compiled.Execute(&out, data); err != nil {
		panic(err)
	}
	return out.String()
}

func mustLoad(source string) *catalog {
	c, err := load(source)
	if err != nil {
		panic(fmt.Errorf("prompts.yaml: %w", err))
	}
	return c
}

func load(source string) (*catalog, error) {
	var c catalog
	d := yaml.NewDecoder(strings.NewReader(source))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return nil, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("expected one YAML document")
	}
	if err := prepare(reflect.ValueOf(&c).Elem(), ""); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate every prompt at startup and identify missing entries by YAML path.
func prepare(v reflect.Value, path string) error {
	if m, ok := v.Addr().Interface().(interface{ prepare(string) error }); ok {
		return m.prepare(path)
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			name := f.Tag.Get("yaml")
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			fieldPath := strings.TrimPrefix(path+"."+name, ".")
			if err := prepare(v.Field(i), fieldPath); err != nil {
				return err
			}
		}
	case reflect.String:
		if strings.TrimSpace(v.String()) == "" {
			return fmt.Errorf("%s: missing text", path)
		}
	}
	return nil
}
