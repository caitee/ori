package cron

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

func TestRestartFiresPersistedReminderAndHonorsRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	initial := NewCronService(path, nil, nil, nil)
	at := time.Now().Add(150 * time.Millisecond).UnixMilli()
	for _, text := range []string{"keep", "remove"} {
		job, err := initial.AddJob(t.Context(), text, CronSchedule{Kind: "at", AtMs: at}, CronPayload{Message: text, SessionKey: "thread"}, true)
		if err != nil {
			t.Fatal(err)
		}
		if text == "remove" {
			ok, err := initial.RemoveJob(t.Context(), job.ID, func(CronPayload) bool { return true })
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
	}
	delivered := make(chan string, 2)
	restored := NewCronService(path, nil, nil, func(_ context.Context, j *CronJob) error { delivered <- j.Payload.Message; return nil })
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
	scheduler := NewCronService(path, nil, nil, nil)
	_, err := scheduler.AddJob(t.Context(), "x", CronSchedule{Kind: "every", EveryMs: 2000}, CronPayload{}, false)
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
	scheduler := NewCronService(path, nil, nil, func(ctx context.Context, _ *CronJob) error { close(entered); <-ctx.Done(); return ctx.Err() })
	job, err := scheduler.AddJob(t.Context(), "waiting", CronSchedule{Kind: "at", AtMs: time.Now().Add(100 * time.Millisecond).UnixMilli()}, CronPayload{SessionKey: "thread"}, true)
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
	restored := NewCronService(path, nil, nil, nil)
	jobs, err := restored.ListJobs(true)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("lost unacknowledged reminder: %v, %v", jobs, err)
	}
}

func TestSharedReminderHasOneDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	writer := NewCronService(path, nil, nil, nil)
	job, err := writer.AddJob(t.Context(), "once", CronSchedule{Kind: "at", AtMs: time.Now().Add(100 * time.Millisecond).UnixMilli()}, CronPayload{}, true)
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan string, 2)
	release := make(chan struct{})
	deliver := func(ctx context.Context, j *CronJob) error {
		entered <- j.ID
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var workers []*CronService
	for range 2 {
		worker := NewCronService(path, nil, nil, deliver)
		if err := worker.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(worker.Stop)
		workers = append(workers, worker)
	}
	select {
	case id := <-entered:
		if id != job.ID {
			t.Fatalf("delivered %q, want %q", id, job.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("neither worker delivered")
	}
	select {
	case <-entered:
		t.Fatal("both workers delivered the same reminder")
	case <-time.After(100 * time.Millisecond):
	}
	// The delivery lock must leave the store available during a slow handoff.
	other, err := writer.AddJob(t.Context(), "later", CronSchedule{Kind: "every", EveryMs: 3600000}, CronPayload{}, false)
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		jobs, err := writer.ListJobs(true)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) == 1 && jobs[0].ID == other.ID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("acknowledgement lost a concurrent edit or left the reminder scheduled")
		}
		time.Sleep(time.Millisecond)
	}
	for _, worker := range workers {
		worker.Stop()
	}
	if len(entered) != 0 {
		t.Fatal("second delivery after acknowledgement")
	}
}

func TestWorkerDiscoversReminderAddedByAnotherInstance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	delivered := make(chan string, 1)
	worker := NewCronService(path, nil, nil, func(_ context.Context, j *CronJob) error { delivered <- j.ID; return nil })
	if err := worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer worker.Stop()
	writer := NewCronService(path, nil, nil, nil)
	job, err := writer.AddJob(t.Context(), "external", CronSchedule{Kind: "at", AtMs: time.Now().Add(50 * time.Millisecond).UnixMilli()}, CronPayload{}, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-delivered:
		if id != job.ID {
			t.Fatalf("got %q, want %q", id, job.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker missed external reminder")
	}
}

func TestConcurrentReminderStoreUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	const workers = 12
	results := make(chan error, workers)
	start := make(chan struct{})
	owner := NewCronService(path, nil, nil, nil)
	for i := range workers {
		remove, err := owner.AddJob(t.Context(), "remove", CronSchedule{Kind: "every", EveryMs: 3600000}, CronPayload{}, false)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			writer := NewCronService(path, nil, nil, nil)
			if _, err := writer.AddJob(t.Context(), fmt.Sprint(i), CronSchedule{Kind: "every", EveryMs: 3600000}, CronPayload{}, false); err != nil {
				results <- err
				return
			}
			ok, err := writer.RemoveJob(t.Context(), remove.ID, func(CronPayload) bool { return true })
			if err == nil && !ok {
				err = fmt.Errorf("lost existing reminder %s", remove.ID)
			}
			results <- err
		}()
	}
	close(start)
	for range workers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	jobs, err := owner.ListJobs(true)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, job := range jobs {
		names[job.Name] = true
	}
	if len(jobs) != workers || len(names) != workers || names["remove"] {
		t.Fatalf("stored jobs: %v", names)
	}
}

func TestFailedHandoffCanBeRetriedByAnotherWorker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	entered := make(chan struct{})
	first := NewCronService(path, nil, nil, func(ctx context.Context, _ *CronJob) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	})
	j, err := first.AddJob(t.Context(), "once", CronSchedule{Kind: "at", AtMs: time.Now().Add(50 * time.Millisecond).UnixMilli()}, CronPayload{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer first.Stop()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first delivery never began")
	}
	delivered := make(chan string, 1)
	retry := NewCronService(path, nil, nil, func(_ context.Context, j *CronJob) error { delivered <- j.ID; return nil })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := retry.fireDue(ctx, j); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting worker returned %v", err)
	}
	first.Stop()
	if err := retry.fireDue(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-delivered:
		if id != j.ID {
			t.Fatalf("retried %s, want %s", id, j.ID)
		}
	default:
		t.Fatal("interrupted handoff was lost")
	}
}

func TestStopCancelsWaitForReminderStoreLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	delivered := make(chan struct{})
	worker := NewCronService(path, nil, nil, func(context.Context, *CronJob) error { close(delivered); return nil })
	job, err := worker.AddJob(t.Context(), "test", CronSchedule{Kind: "at", AtMs: time.Now().Add(50 * time.Millisecond).UnixMilli()}, CronPayload{}, true)
	if err != nil {
		t.Fatal(err)
	}
	lock := flock.New(path + ".lock")
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("delivery did not start")
	}
	stopped := make(chan struct{})
	go func() { worker.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop waited for the external writer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := worker.RemoveJob(ctx, job.ID, func(CronPayload) bool { return true }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("remove: %v", err)
	}
	if _, err := worker.AddJob(ctx, "cancelled", CronSchedule{Kind: "every", EveryMs: 1}, CronPayload{}, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("add: %v", err)
	}
	jobs, err := worker.ListJobs(true)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("cancelled edit changed the store: %v, %v", jobs, err)
	}
}

func TestConfirmedReminderSurvivesShutdownWithBusyStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	lock := flock.New(path + ".lock")
	defer lock.Close()
	sent := 0
	accepted := make(chan struct{})
	worker := NewCronService(path, nil, nil, func(context.Context, *CronJob) error {
		sent++
		if err := lock.Lock(); err != nil {
			return err
		}
		close(accepted)
		return nil
	})
	_, err := worker.AddJob(t.Context(), "once", CronSchedule{Kind: "at", AtMs: time.Now().Add(30 * time.Millisecond).UnixMilli()}, CronPayload{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer worker.Stop()
	select {
	case <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery did not start")
	}
	worker.Stop()
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	// No CLI is attached on the next host. It may merge the receipt without delivering.
	next := NewCronService(path, func(CronPayload) bool { return false }, nil, func(context.Context, *CronJob) error { sent++; return nil })
	if err := next.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer next.Stop()
	deadline := time.Now().Add(3 * time.Second)
	for {
		jobs, err := next.ListJobs(true)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("offline recovery did not commit the receipt")
		}
		time.Sleep(5 * time.Millisecond)
	}
	next.Stop()
	if sent != 1 {
		t.Fatalf("accepted reminder sent %d times", sent)
	}
}

func TestUnrelatedRemindersDoNotWaitForAcknowledgment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	// These IDs used to collide in the same one-byte delivery lock bucket.
	now := time.Now().UnixMilli()
	first := &CronJob{ID: "one", Enabled: true, Payload: CronPayload{SessionKey: "first"}, State: CronJobState{NextRunAtMs: &now}}
	second := &CronJob{ID: "36", Enabled: true, Payload: CronPayload{SessionKey: "second"}, State: CronJobState{NextRunAtMs: &now}}
	if err := writeJSON(path, CronStore{Version: 1, Jobs: []*CronJob{first, second}}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	worker := NewCronService(path, nil, nil, func(ctx context.Context, j *CronJob) error {
		if j.ID == first.ID {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() { finished <- worker.fireDue(ctx, first) }()
	defer func() { cancel(); <-finished }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first did not start")
	}
	deadline, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := worker.fireDue(deadline, second); err != nil {
		t.Fatalf("unrelated reminder blocked: %v", err)
	}
	jobs, err := worker.ListJobs(false)
	if err != nil || len(jobs) != 1 || jobs[0].ID != first.ID {
		t.Fatal(jobs, err)
	}
}

func TestRetryableFailurePersistsBackoffAndPreparedReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	prepared, sent := 0, 0
	newWorker := func() *CronService {
		return NewCronService(path, nil, func(context.Context, *CronJob) (string, error) { prepared++; return "reply", nil }, func(context.Context, *CronJob) error { sent++; return errors.New("temporarily unavailable") })
	}
	worker := newWorker()
	job, err := worker.AddJob(t.Context(), "once", CronSchedule{Kind: "at", AtMs: time.Now().Add(time.Second).UnixMilli()}, CronPayload{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.fireDue(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	retry := newWorker()
	if err := retry.fireDue(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	jobs, err := retry.ListJobs(true)
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	state := jobs[0].State
	if prepared != 1 || sent != 1 || state.RetryAtMs <= time.Now().UnixMilli() || state.DeliveryText != "reply" || state.LastError == "" {
		t.Fatalf("prepared %d sent %d state %+v", prepared, sent, state)
	}
}

func TestSchedulerBoundsBacklogByConversation(t *testing.T) {
	now := time.Now().UnixMilli()
	s := NewCronService("", nil, nil, nil)
	s.store = &CronStore{}
	// An early backlog for one chat must leave room for other conversations.
	for i := range 3 * maxConcurrentDeliveries {
		key := "shared"
		if i >= maxConcurrentDeliveries {
			key = fmt.Sprint(i)
		}
		s.store.Jobs = append(s.store.Jobs, &CronJob{ID: fmt.Sprint(i), Enabled: true, Payload: CronPayload{SessionKey: key}, State: CronJobState{NextRunAtMs: &now}})
	}
	active := map[string]bool{"already running": true}
	due, _, err := s.schedule(active)
	if err != nil || len(due) != maxConcurrentDeliveries-1 {
		t.Fatal(len(due), err)
	}
	for _, job := range due {
		key := job.Payload.conversationKey()
		if active[key] {
			t.Fatalf("duplicate conversation %q", key)
		}
		active[key] = true
	}
	if due, _, err = s.schedule(active); err != nil || len(due) != 0 {
		t.Fatal(due, err)
	}
	delete(active, "shared")
	due, _, err = s.schedule(active)
	if err != nil || len(due) != 1 || due[0].Payload.SessionKey != "shared" {
		t.Fatal(due, err)
	}
}
