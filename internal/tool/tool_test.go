package tool

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"ori/internal/llm"
)

func TestCastParamsPrimitives(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"n": map[string]any{"type": "integer"},
			"f": map[string]any{"type": "number"},
			"s": map[string]any{"type": "string"},
			"b": map[string]any{"type": "boolean"},
		},
	}
	in := map[string]any{
		"n": "42",
		"f": "3.14",
		"s": 7,
		"b": "yes",
	}
	out := CastParams(in, schema)
	if out["n"] != 42 {
		t.Errorf("n = %v", out["n"])
	}
	if out["f"] != 3.14 {
		t.Errorf("f = %v", out["f"])
	}
	if out["s"] != "7" {
		t.Errorf("s = %v", out["s"])
	}
	if out["b"] != true {
		t.Errorf("b = %v", out["b"])
	}
}

func TestCastParamsNestedArray(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"xs": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "integer"},
			},
		},
	}
	in := map[string]any{"xs": []any{"1", "2", "3"}}
	out := CastParams(in, schema)
	xs := out["xs"].([]any)
	for i, want := range []int{1, 2, 3} {
		if xs[i] != want {
			t.Errorf("xs[%d] = %v; want %d", i, xs[i], want)
		}
	}
}

func TestValidateParamsRequired(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []any{"a", "b"},
		"properties": map[string]any{
			"a": map[string]any{"type": "string"},
			"b": map[string]any{"type": "integer"},
		},
	}
	errs := ValidateParams(map[string]any{"a": "ok"}, schema)
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %v", errs)
	}
}

func TestValidateParamsEnum(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{"type": "string", "enum": []any{"a", "b"}},
		},
	}
	if errs := ValidateParams(map[string]any{"mode": "c"}, schema); len(errs) != 1 {
		t.Fatalf("expected enum violation, got %v", errs)
	}
	if errs := ValidateParams(map[string]any{"mode": "a"}, schema); len(errs) != 0 {
		t.Fatalf("expected no error, got %v", errs)
	}
}

func TestValidateParamsRange(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"n": map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
		},
	}
	if errs := ValidateParams(map[string]any{"n": -1}, schema); len(errs) != 1 {
		t.Fatalf("expected minimum violation")
	}
	if errs := ValidateParams(map[string]any{"n": 11}, schema); len(errs) != 1 {
		t.Fatalf("expected maximum violation")
	}
	if errs := ValidateParams(map[string]any{"n": 5}, schema); len(errs) != 0 {
		t.Fatalf("expected valid, got %v", errs)
	}
}

// --- registry ---

func TestRegistryConcurrency(t *testing.T) {
	r := NewRegistry()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "t" + string(rune('a'+i%26))
			r.Register(&syntheticTool{name: name})
		}(i)
	}
	wg.Wait()
	if len(r.All()) == 0 {
		t.Fatalf("no tools registered")
	}
}

func TestRegistryExecuteValidatesAndCasts(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []any{"n"},
		"properties": map[string]any{
			"n": map[string]any{"type": "integer"},
		},
	}
	received := map[string]any{}
	r := NewRegistry()
	r.Register(&syntheticTool{
		name:   "sum",
		params: schema,
		exec: func(args map[string]any) (*Result, error) {
			received = args
			return &Result{}, nil
		},
	})

	// String "42" must be cast to int 42 before reaching the tool.
	if _, err := r.Execute(context.Background(), "sum", "1", map[string]any{"n": "42"}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if received["n"] != 42 {
		t.Fatalf("n not cast: %v (%T)", received["n"], received["n"])
	}

	// Missing required field.
	if _, err := r.Execute(context.Background(), "sum", "2", map[string]any{}, nil); err == nil {
		t.Fatalf("expected validation error")
	}
}

func TestRegistryExecuteMissingTool(t *testing.T) {
	r := NewRegistry()
	_, err := r.Execute(context.Background(), "nope", "x", nil, nil)
	if err == nil {
		t.Fatalf("expected missing-tool error")
	}
}

func TestRegistryPreservesExecutionError(t *testing.T) {
	failure := errors.New("boom")
	reg := NewRegistry()
	reg.Register(&syntheticTool{name: "fail", exec: func(map[string]any) (*Result, error) { return nil, failure }})
	if _, err := reg.Execute(t.Context(), "fail", "id", nil, nil); !errors.Is(err, failure) {
		t.Fatalf("got %v, want %v", err, failure)
	}
}

type syntheticTool struct {
	name   string
	params map[string]any
	exec   func(args map[string]any) (*Result, error)
}

func (s *syntheticTool) Name() string                 { return s.name }
func (s *syntheticTool) Label() string                { return s.name }
func (s *syntheticTool) Description() string          { return s.name }
func (s *syntheticTool) Parameters() map[string]any   { return s.params }
func (s *syntheticTool) ExecutionMode() ExecutionMode { return ExecutionDefault }
func (s *syntheticTool) PrepareArguments(r map[string]any) (map[string]any, error) {
	return r, nil
}
func (s *syntheticTool) Execute(ctx context.Context, id string, args map[string]any, u UpdateFn) (*Result, error) {
	return s.exec(args)
}

func TestPrepareArgumentsPreservesJSONValues(t *testing.T) {
	// MCP tools can publish references and unions in their argument schemas.
	input := map[string]any{"value": 7}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"referenced": map[string]any{"$ref": "#/$defs/value"},
			"choice":     map[string]any{"type": []any{"string", "object"}},
			"optional":   map[string]any{"type": []any{"string", "null"}},
		},
		"required": []any{"choice"},
	}
	raw := map[string]any{"referenced": input, "choice": input, "optional": nil}
	prepared, err := PrepareCallArguments(&syntheticTool{params: schema}, raw)
	if err != nil || !reflect.DeepEqual(prepared, raw) {
		t.Fatalf("prepared = %#v, error = %v", prepared, err)
	}
	integer := &syntheticTool{params: map[string]any{
		"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}},
	}}
	if _, err := PrepareCallArguments(integer, map[string]any{"n": 1.5}); err == nil {
		t.Fatal("fractional argument was silently truncated")
	}

}

func TestNullableObjectCastsNestedInteger(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"filter":{"type":["object","null"],"properties":{"count":{"type":"integer"}}}}}`), &schema); err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{nil, map[string]any{"count": float64(1)}, map[string]any{"count": json.Number("1e0")}} {
		prepared, err := PrepareCallArguments(&syntheticTool{params: schema}, map[string]any{"filter": value})
		if err != nil {
			t.Fatal(err)
		}
		if value == nil {
			if prepared["filter"] != nil {
				t.Fatalf("changed null: %v", prepared)
			}
		} else if got := prepared["filter"].(map[string]any)["count"]; got != 1 {
			t.Fatalf("count = %#v (%T)", got, got)
		}
	}
}

func TestExactNumericBounds(t *testing.T) {
	const id = json.Number("9007199254740993")
	for _, typ := range []string{"integer", "number"} {
		prop := map[string]any{"type": typ, "maximum": json.Number("9007199254740992")}
		schema := map[string]any{"type": "object", "properties": map[string]any{"id": prop}}
		args := map[string]any{"id": id}
		if _, err := PrepareCallArguments(&syntheticTool{params: schema}, args); err == nil {
			t.Fatalf("%s accepted id above maximum", typ)
		}
		prop["maximum"] = id
		prepared, err := PrepareCallArguments(&syntheticTool{params: schema}, args)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(prepared)
		if err != nil || string(raw) != `{"id":9007199254740993}` {
			t.Fatalf("%s arguments = %s, %v", typ, raw, err)
		}
	}
}

type schemaBlockingTool struct {
	syntheticTool
	started chan struct{}
	release chan struct{}
}

func (t *schemaBlockingTool) Parameters() map[string]any {
	close(t.started)
	<-t.release
	return nil
}

func TestReplaceMatchingPublishesWhileReaderBuildsPriorDefinitions(t *testing.T) {
	reg := NewRegistry()
	old := &schemaBlockingTool{syntheticTool: syntheticTool{name: "old"}, started: make(chan struct{}), release: make(chan struct{})}
	reg.Register(old)
	reg.Register(&syntheticTool{name: "common"})
	read := make(chan []llm.Tool, 1)
	go func() { read <- reg.Definitions() }()
	<-old.started
	changed := make(chan struct{})
	go func() {
		reg.ReplaceMatching(func(t AgentTool) bool { return t == old }, []AgentTool{&syntheticTool{name: "new"}})
		close(changed)
	}()
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Error("building a tool schema blocked publication")
	}
	close(old.release)
	defs := <-read
	<-changed
	if len(defs) != 2 || !slices.ContainsFunc(defs, func(t llm.Tool) bool { return t.Name == "old" }) || !slices.ContainsFunc(defs, func(t llm.Tool) bool { return t.Name == "common" }) {
		t.Fatalf("prior definitions = %+v", defs)
	}
	if len(reg.All()) != 2 || reg.Has("old") || !reg.Has("new") || !reg.Has("common") {
		t.Fatalf("current tools = %+v", reg.All())
	}
}
