package crontool

import (
	"path/filepath"
	"strings"
	"testing"

	"ori/internal/bus"
	"ori/internal/cron"
	"ori/internal/tool"
	"ori/internal/tool/tooltest"
)

func TestCronIntervalAfterArgumentValidation(t *testing.T) {
	service := cron.NewCronService(filepath.Join(t.TempDir(), "jobs.json"), nil, nil, nil)
	cronTool := NewCronTool(service, nil)
	ctx := bus.WithOrigin(t.Context(), bus.Origin{Channel: "cli", ChatID: "test", SessionKey: "thread"})
	registry := tool.NewRegistry()
	registry.Register(cronTool)
	result, err := registry.Execute(ctx, "cron", "1", map[string]any{
		"action": "add", "message": "reminder", "every_seconds": float64(30),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := service.ListJobs(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Schedule.EveryMs != 30000 || jobs[0].Payload.SessionKey != "thread" || jobs[0].Payload.To != "test" {
		t.Fatalf("unexpected scheduled jobs: %+v", jobs)
	}
	id := jobs[0].ID
	other := bus.WithOrigin(t.Context(), bus.Origin{Channel: "cli", ChatID: "test", SessionKey: "another-thread"})
	for _, args := range []map[string]any{{"action": "list"}, {"action": "remove", "job_id": id}} {
		res, err := registry.Execute(other, "cron", "call", args, nil)
		if err != nil {
			t.Fatal(err)
		}
		if text := tooltest.SingleText(t, res); strings.Contains(text, "reminder") || strings.Contains(text, "Removed") {
			t.Fatalf("cross-session access: %s", text)
		}
	}
	if jobs, err := service.ListJobs(false); err != nil || len(jobs) != 1 {
		t.Fatal("another session removed the reminder")
	}

	if !strings.Contains(tooltest.SingleText(t, result), id) {
		t.Fatalf("missing job ID in add result %+v", result)
	}
	for _, step := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"action": "list"}, "every 30s"},
		{map[string]any{"action": "remove", "job_id": id}, "Removed job " + id},
		{map[string]any{"action": "list"}, "No scheduled jobs."},
	} {
		result, err := registry.Execute(ctx, "cron", "call", step.args, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := tooltest.SingleText(t, result); !strings.Contains(got, step.want) {
			t.Fatalf("got %q, want %q", got, step.want)
		}
	}
}
