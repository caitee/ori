package cron

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/robfig/cron/v3"
)

const maxRunHistory = 20
const maxConcurrentDeliveries = 8

// CronService owns the reminder store and a single timer worker.
type CronService struct {
	canDeliver func(CronPayload) bool
	storePath  string
	prepare    func(context.Context, *CronJob) (string, error)
	onJob      func(context.Context, *CronJob) error
	mu         sync.Mutex
	store      *CronStore
	storeFile  os.FileInfo
	wake       chan struct{}
	cancel     context.CancelFunc
	done       chan struct{}
}

// NewCronService constructs a scheduler. Start enables delivery of due jobs.
func NewCronService(path string, canDeliver func(CronPayload) bool, prepare func(context.Context, *CronJob) (string, error), onJob func(context.Context, *CronJob) error) *CronService {
	return &CronService{storePath: path, canDeliver: canDeliver, prepare: prepare, onJob: onJob, wake: make(chan struct{}, 1)}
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
	var deliveries sync.WaitGroup
	defer deliveries.Wait()
	active := make(map[string]bool)
	finished := make(chan string)
	for ctx.Err() == nil {
		due, wait, err := s.schedule(active)
		if err != nil {
			slog.Error("cron scheduler", "error", err)
			wait = time.Second
		}
		for _, job := range due {
			key := job.Payload.conversationKey()
			active[key] = true
			deliveries.Add(1)
			go func() {
				defer deliveries.Done()
				if err := s.fireDue(ctx, job); err != nil && ctx.Err() == nil {
					slog.Error("deliver reminder", "job", job.ID, "error", err)
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Second):
					}
				}
				select {
				case finished <- key:
				case <-ctx.Done():
				}
			}()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case key := <-finished:
			delete(active, key)
		case <-s.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// schedule snapshots due occurrences. Other conversations can continue while
// delivery waits for a model, a channel, or acknowledgment from the CLI.
func (s *CronService) schedule(active map[string]bool) ([]*CronJob, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wait := time.Duration(math.MaxInt64)
	if s.storePath != "" {
		wait = time.Second
		if err := s.loadLocked(); err != nil {
			return nil, wait, err
		}
	}
	if len(active) >= maxConcurrentDeliveries {
		return nil, wait, nil
	}
	busy := make(map[string]bool, maxConcurrentDeliveries)
	for key := range active {
		busy[key] = true
	}
	now := time.Now()
	var due []*CronJob
	for _, j := range s.store.Jobs {
		if !j.Enabled || j.State.NextRunAtMs == nil {
			continue
		}
		key := j.Payload.conversationKey()
		if busy[key] {
			continue
		}
		delay := time.UnixMilli(max(*j.State.NextRunAtMs, j.State.RetryAtMs)).Sub(now)
		if delay <= 0 {
			if !s.deliverable(j) {
				// Any host can finish bookkeeping for a previously accepted delivery.
				if s.storePath == "" {
					continue
				}
				if _, err := os.Stat(s.occurrencePath(j) + ".receipt"); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return nil, wait, err
				}
			}
			busy[key] = true
			due = append(due, cloneJob(j))
			if len(busy) == maxConcurrentDeliveries {
				break
			}
		} else {
			wait = min(wait, delay)
		}
	}
	return due, wait, nil
}

func (p CronPayload) conversationKey() string {
	return cmp.Or(p.SessionKey, p.Channel+":"+p.To)
}

func (s *CronService) deliverable(j *CronJob) bool {
	return j.Enabled && (s.canDeliver == nil || s.canDeliver(j.Payload))
}

// AddJob commits a reminder before acknowledging it to the caller.
func (s *CronService) AddJob(ctx context.Context, name string, schedule CronSchedule, payload CronPayload, deleteAfterRun bool) (*CronJob, error) {
	unlock, err := s.lockForUpdate(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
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
func (s *CronService) RemoveJob(ctx context.Context, id string, owns func(CronPayload) bool) (bool, error) {
	unlock, err := s.lockForUpdate(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for i, j := range s.store.Jobs {
		if j.ID == id && owns(j.Payload) {
			if err := s.saveLocked(slices.Delete(slices.Clone(s.store.Jobs), i, i+1)); err != nil {
				return false, err
			}
			if s.storePath != "" && j.State.NextRunAtMs != nil {
				removeOccurrenceFiles(s.occurrencePath(j))
			}
			return true, nil
		}
	}
	return false, nil
}

// lockForUpdate holds the process and workspace locks across the entire
// read-modify-rename operation. The sibling lock survives store replacement.
func (s *CronService) lockForUpdate(ctx context.Context) (func(), error) {
	var lock *flock.Flock
	if s.storePath != "" {
		if err := os.MkdirAll(filepath.Dir(s.storePath), 0700); err != nil {
			return nil, err
		}
		lock = flock.New(s.storePath + ".lock")
		// Commit a completed handoff even during shutdown if the lock is
		// immediately available. Only waiting for another writer needs cancellation.
		locked, err := lock.TryLock()
		if err != nil {
			return nil, err
		}
		if !locked {
			if _, err := lock.TryLockContext(ctx, 25*time.Millisecond); err != nil {
				return nil, err
			}
		}
	}
	s.mu.Lock()
	unlock := func() {
		s.mu.Unlock()
		if lock != nil {
			lock.Close()
		}
	}
	s.storeFile = nil
	if err := s.loadLocked(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func (s *CronService) loadLocked() error {
	if s.storePath != "" {
		info, err := os.Stat(s.storePath)
		if err == nil {
			if s.storeFile != nil && os.SameFile(info, s.storeFile) && info.ModTime().Equal(s.storeFile.ModTime()) {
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
			s.storeFile = info
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if s.store != nil {
		return nil
	}
	s.store = &CronStore{Version: 1}
	s.storeFile = nil
	return nil
}

func (s *CronService) saveLocked(jobs []*CronJob) error {
	store := &CronStore{Version: 1, Jobs: jobs}
	if s.storePath != "" {
		if err := writeJSON(s.storePath, store); err != nil {
			return err
		}
		if info, err := os.Stat(s.storePath); err == nil {
			s.storeFile = info
		}
	}
	s.store = store
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// writeJSON replaces a complete file on the same filesystem.
func writeJSON(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".cron-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
