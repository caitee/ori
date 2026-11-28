package cron

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

const maxRunHistory = 20

// CronService owns the reminder store and a single timer worker.
type CronService struct {
	storePath string
	onJob     func(context.Context, *CronJob) error
	mu        sync.Mutex
	store     *CronStore
	mtime     time.Time
	wake      chan struct{}
	cancel    context.CancelFunc
	done      chan struct{}
}

// NewCronService constructs a scheduler. Start enables delivery of due jobs.
func NewCronService(path string, onJob func(context.Context, *CronJob) error) *CronService {
	return &CronService{storePath: path, onJob: onJob, wake: make(chan struct{}, 1)}
}

func nextRun(s CronSchedule, now time.Time) (int64, error) {
	switch s.Kind {
	case "at":
		if s.AtMs <= now.UnixMilli() {
			return 0, fmt.Errorf("scheduled time must be in the future")
		}
		return s.AtMs, nil
	case "every":
		if s.EveryMs <= 0 || s.EveryMs > (1<<63-1)-now.UnixMilli() {
			return 0, fmt.Errorf("invalid reminder interval")
		}
		return now.UnixMilli() + s.EveryMs, nil
	case "cron":
		expr := s.Expr
		if s.TZ != "" {
			if _, err := time.LoadLocation(s.TZ); err != nil {
				return 0, err
			}
			expr = "CRON_TZ=" + s.TZ + " " + expr
		}
		plan, err := cron.ParseStandard(expr)
		if err != nil {
			return 0, err
		}
		next := plan.Next(now)
		if next.IsZero() {
			return 0, fmt.Errorf("schedule has no future occurrence")
		}
		return next.UnixMilli(), nil
	default:
		return 0, fmt.Errorf("unknown reminder schedule %q", s.Kind)
	}
}

// Start loads stored reminders and runs the timer until cancellation or Stop.
func (s *CronService) Start(parent context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return fmt.Errorf("cron already started")
	}
	if err := s.loadLocked(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.done = make(chan struct{})
	go s.run(ctx, s.done)
	return nil
}

// Stop waits for any active delivery to finish.
func (s *CronService) Stop() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}
func (s *CronService) run(ctx context.Context, done chan struct{}) {
	defer func() { s.mu.Lock(); s.cancel = nil; close(done); s.mu.Unlock() }()
	for ctx.Err() == nil {
		s.mu.Lock()
		next := s.nextWakeLocked()
		s.mu.Unlock()
		var timer *time.Timer
		var tick <-chan time.Time
		if next != nil {
			timer = time.NewTimer(time.Until(time.UnixMilli(*next)))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-tick:
			if ctx.Err() == nil {
				if err := s.fireDue(ctx); err != nil {
					slog.Error("cron delivery", "error", err)
					retry := time.NewTimer(time.Second)
					select {
					case <-ctx.Done():
					case <-retry.C:
					}
					retry.Stop()
				}
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
func (s *CronService) nextWakeLocked() *int64 {
	var earliest *int64
	for _, j := range s.store.Jobs {
		if n := j.State.NextRunAtMs; j.Enabled && n != nil && (earliest == nil || *n < *earliest) {
			earliest = n
		}
	}
	return earliest
}

// Deliver one due job at a time. The next loop immediately wakes for other
// overdue jobs. A failed handoff leaves the reminder eligible for retry.
func (s *CronService) fireDue(ctx context.Context) error {
	s.mu.Lock()
	if err := s.loadLocked(); err != nil {
		s.mu.Unlock()
		return err
	}
	var job *CronJob
	now := time.Now().UnixMilli()
	for _, j := range s.store.Jobs {
		if j.Enabled && j.State.NextRunAtMs != nil && *j.State.NextRunAtMs <= now {
			job = cloneJob(j)
			break
		}
	}
	s.mu.Unlock()
	if job == nil {
		return nil
	}
	if s.onJob == nil {
		return fmt.Errorf("reminder delivery is unavailable")
	}
	if err := s.onJob(ctx, job); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	for i, current := range s.store.Jobs {
		if current.ID != job.ID {
			continue
		}
		jobs := slices.Clone(s.store.Jobs)
		updated := afterRun(current, time.Now())
		if updated == nil {
			jobs = slices.Delete(jobs, i, i+1)
		} else {
			jobs[i] = updated
		}
		return s.saveLocked(jobs)
	}
	return nil
}
func afterRun(j *CronJob, now time.Time) *CronJob {
	if j.Schedule.Kind == "at" && j.DeleteAfterRun {
		return nil
	}
	updated := *j
	ms := now.UnixMilli()
	updated.UpdatedAtMs = ms
	updated.State.LastRunAtMs = &ms
	updated.State.LastStatus = "ok"
	history := append(slices.Clone(j.State.RunHistory), CronRunRecord{RunAtMs: ms, Status: "ok"})
	updated.State.RunHistory = history[max(0, len(history)-maxRunHistory):]
	next, err := nextRun(j.Schedule, now)
	if err != nil {
		updated.Enabled = false
		updated.State.NextRunAtMs = nil
	} else {
		updated.State.NextRunAtMs = &next
	}
	return &updated
}

// AddJob commits a reminder before acknowledging it to the caller.
func (s *CronService) AddJob(name string, schedule CronSchedule, payload CronPayload, deleteAfterRun bool) (*CronJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	now := time.Now()
	next, err := nextRun(schedule, now)
	if err != nil {
		return nil, err
	}
	id := make([]byte, 12)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	job := &CronJob{ID: fmt.Sprintf("%x", id), Name: name, Enabled: true, Schedule: schedule, Payload: payload, State: CronJobState{NextRunAtMs: &next}, CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(), DeleteAfterRun: deleteAfterRun}
	if err := s.saveLocked(append(slices.Clone(s.store.Jobs), job)); err != nil {
		return nil, err
	}
	return cloneJob(job), nil
}
func cloneJob(j *CronJob) *CronJob {
	out := *j
	out.State.RunHistory = slices.Clone(j.State.RunHistory)
	if j.State.NextRunAtMs != nil {
		v := *j.State.NextRunAtMs
		out.State.NextRunAtMs = &v
	}
	if j.State.LastRunAtMs != nil {
		v := *j.State.LastRunAtMs
		out.State.LastRunAtMs = &v
	}
	return &out
}

// ListJobs returns independent snapshots ordered by their next delivery time.
func (s *CronService) ListJobs(includeDisabled bool) ([]*CronJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	var jobs []*CronJob
	for _, j := range s.store.Jobs {
		if includeDisabled || j.Enabled {
			jobs = append(jobs, cloneJob(j))
		}
	}
	sort.SliceStable(jobs, func(i, j int) bool {
		a, b := jobs[i].State.NextRunAtMs, jobs[j].State.NextRunAtMs
		return a != nil && (b == nil || *a < *b)
	})
	return jobs, nil
}

// RemoveJob removes a reminder only if it belongs to the requesting conversation.
func (s *CronService) RemoveJob(id string, owns func(CronPayload) bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return false, err
	}
	for i, j := range s.store.Jobs {
		if j.ID == id && owns(j.Payload) {
			err := s.saveLocked(slices.Delete(slices.Clone(s.store.Jobs), i, i+1))
			return err == nil, err
		}
	}
	return false, nil
}

func (s *CronService) loadLocked() error {
	if s.storePath != "" {
		info, err := os.Stat(s.storePath)
		if err == nil {
			if s.store != nil && info.ModTime().Equal(s.mtime) {
				return nil
			}
			data, err := os.ReadFile(s.storePath)
			if err != nil {
				return err
			}
			var store CronStore
			if err := json.Unmarshal(data, &store); err != nil {
				return err
			}
			for _, j := range store.Jobs {
				if j == nil || j.ID == "" {
					return fmt.Errorf("invalid reminder in %s", s.storePath)
				}
			}
			s.store = &store
			s.mtime = info.ModTime()
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if s.store != nil {
		return nil
	}
	s.store = &CronStore{Version: 1}
	return nil
}

func (s *CronService) saveLocked(jobs []*CronJob) error {
	store := &CronStore{Version: 1, Jobs: jobs}
	if s.storePath != "" {
		dir := filepath.Dir(s.storePath)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, ".jobs-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		err = json.NewEncoder(f).Encode(store)
		if err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if err = os.Rename(f.Name(), s.storePath); err != nil {
			return err
		}
		if info, err := os.Stat(s.storePath); err == nil {
			s.mtime = info.ModTime()
		}
	}
	s.store = store
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}
