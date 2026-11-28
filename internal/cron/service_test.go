package cron

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestartFiresPersistedReminderAndHonorsRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	initial := NewCronService(path, nil)
	at := time.Now().Add(150 * time.Millisecond).UnixMilli()
	for _, text := range []string{"keep", "remove"} {
		job, err := initial.AddJob(text, CronSchedule{Kind: "at", AtMs: at}, CronPayload{Message: text, SessionKey: "thread"}, true)
		if err != nil {
			t.Fatal(err)
		}
		if text == "remove" {
			ok, err := initial.RemoveJob(job.ID, func(CronPayload) bool { return true })
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
	}
	delivered := make(chan string, 2)
	restored := NewCronService(path, func(_ context.Context, j *CronJob) error { delivered <- j.Payload.Message; return nil })
	if err := restored.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer restored.Stop()
	select {
	case msg := <-delivered:
		if msg != "keep" {
			t.Fatal(msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("restored reminder never fired")
	}
	restored.Stop()
	remaining, err := restored.ListJobs(true)
	if err != nil || len(remaining) != 0 || len(delivered) != 0 {
		t.Fatal("unexpected remaining or duplicate reminders")
	}
}
func TestInvalidReminderStoreIsPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	scheduler := NewCronService(path, nil)
	_, err := scheduler.AddJob("x", CronSchedule{Kind: "every", EveryMs: 2000}, CronPayload{}, false)
	if err == nil {
		t.Fatal("acknowledged a reminder without loading the store")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "broken" {
		t.Fatal(string(raw), err)
	}
}

func TestInterruptedDeliveryRemainsScheduled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	entered := make(chan struct{})
	scheduler := NewCronService(path, func(ctx context.Context, _ *CronJob) error { close(entered); <-ctx.Done(); return ctx.Err() })
	job, err := scheduler.AddJob("waiting", CronSchedule{Kind: "at", AtMs: time.Now().Add(100 * time.Millisecond).UnixMilli()}, CronPayload{SessionKey: "thread"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := scheduler.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer scheduler.Stop()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery never started")
	}
	scheduler.Stop()
	restored := NewCronService(path, nil)
	jobs, err := restored.ListJobs(true)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("lost unacknowledged reminder: %v, %v", jobs, err)
	}
}
