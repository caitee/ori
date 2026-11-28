package llm_test

import (
	"testing"

	"ori/internal/llm"
	"ori/internal/llm/protocol"
)

func TestRegistryRegisterGetUnregister(t *testing.T) {
	r := llm.NewRegistry()
	p, err := protocol.New(protocol.Chat, "https://provider.invalid/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	r.Register("first", p, "source-A")
	r.Register("second", p, "source-B")
	if got, err := r.Get("first"); err != nil || got != p {
		t.Fatalf("first provider = %v, error = %v", got, err)
	}
	r.UnregisterSource("source-A")
	if _, err := r.Get("first"); err == nil {
		t.Fatal("removed provider still registered")
	}
	if got, err := r.Get("second"); err != nil || got != p {
		t.Fatalf("second provider = %v, error = %v", got, err)
	}
	r.Unregister("second")
	if names := r.List(); len(names) != 0 {
		t.Fatalf("remaining providers: %v", names)
	}
}

func TestRegistryStreamFnForMissing(t *testing.T) {
	stream := llm.NewRegistry().StreamFnFor("missing")
	events := stream(t.Context(), llm.Model{}, llm.Context{}, llm.StreamOptions{})
	event, ok := <-events
	if !ok || event.Kind != llm.StreamEventError || event.StopReason != llm.StopReasonError || event.ErrorMessage == "" {
		t.Fatalf("missing connection event: %+v", event)
	}
	if _, ok := <-events; ok {
		t.Fatal("stream continued after terminal error")
	}
}
