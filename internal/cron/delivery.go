package cron

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	orierrors "ori/internal/errors"

	"github.com/gofrs/flock"
)

// ErrStopped ends the current occurrence after an explicit user cancellation.
var ErrStopped = errors.New("reminder stopped by user")
var errNotPending = errors.New("reminder is no longer pending on this route")

// CheckPending revalidates the occurrence after waiting for the destination session.
func (s *CronService) CheckPending(job *CronJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	n := s.occurrenceLocked(job)
	if n < 0 || !s.deliverable(s.store.Jobs[n]) {
		return errNotPending
	}
	return nil
}

func (s *CronService) occurrenceLocked(job *CronJob) int {
	return slices.IndexFunc(s.store.Jobs, func(j *CronJob) bool {
		return j.ID == job.ID && j.State.NextRunAtMs != nil && *j.State.NextRunAtMs == *job.State.NextRunAtMs
	})
}

// SaveReply checkpoints the text to deliver if this occurrence is interrupted.
// Before the first tool it holds a recovery notice. A completed turn replaces it with the final reply.
func (s *CronService) SaveReply(ctx context.Context, job *CronJob, text string) error {
	unlock, err := s.lockForUpdate(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	i := s.occurrenceLocked(job)
	if i < 0 {
		return errNotPending
	}
	jobs := slices.Clone(s.store.Jobs)
	jobs[i] = cloneJob(jobs[i])
	jobs[i].State.DeliveryText = text
	if err := s.saveLocked(jobs); err != nil {
		return err
	}
	job.State.DeliveryText = text
	return nil
}

// An occurrence never reuses its files, even for a later run of the same job.
func (s *CronService) occurrencePath(job *CronJob) string {
	return fmt.Sprintf("%s.%x.%d", s.storePath, sha256.Sum256([]byte(job.ID)), *job.State.NextRunAtMs)
}

func removeOccurrenceFiles(prefix string) {
	os.Remove(prefix + ".receipt")
	os.Remove(prefix + ".lock")
}

func (s *CronService) fireDue(ctx context.Context, job *CronJob) error {
	// Serialize only this occurrence. Stale waiters re-read the store after acquiring the lock.
	var receiptPath string
	if s.storePath != "" {
		prefix := s.occurrencePath(job)
		receiptPath = prefix + ".receipt"
		lock := flock.New(prefix + ".lock")
		if _, err := lock.TryLockContext(ctx, 25*time.Millisecond); err != nil {
			return err
		}
		// Once this occurrence leaves the store its lock can never protect later work.
		defer func() {
			lock.Close()
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.loadLocked() == nil && s.occurrenceLocked(job) < 0 {
				removeOccurrenceFiles(prefix)
			}
		}()
	}
	s.mu.Lock()
	err := s.loadLocked()
	if err == nil {
		n := s.occurrenceLocked(job)
		if n < 0 {
			s.mu.Unlock()
			return nil
		}
		job = cloneJob(s.store.Jobs[n])
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}

	// The receipt is independent of the shared jobs.json writer. Even an orderly
	// shutdown while waiting for that writer must not cause another external send.
	var record CronRunRecord
	if receiptPath != "" {
		raw, err := os.ReadFile(receiptPath)
		if err == nil {
			if err := json.Unmarshal(raw, &record); err != nil {
				return err
			}
			return s.finishOccurrence(ctx, job, record)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if !s.deliverable(job) || job.State.RetryAtMs > time.Now().UnixMilli() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = s.deliverOccurrence(ctx, job)
	switch {
	case err == nil:
		record.Status = "ok"
	case errors.Is(err, ErrStopped):
		record.Status = "stopped"
	case errors.Is(err, errNotPending):
		return nil
	case orierrors.IsDeliveryRejected(err):
		record.Status = "failed"
		record.Error = err.Error()
	default:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return s.deferRetry(ctx, job, err)
	}
	record.RunAtMs = time.Now().UnixMilli()
	if receiptPath != "" {
		if err := writeJSON(receiptPath, record); err != nil {
			return err
		}
	}
	return s.finishOccurrence(ctx, job, record)
}

func (s *CronService) deliverOccurrence(ctx context.Context, job *CronJob) error {
	if s.onJob == nil {
		return fmt.Errorf("reminder delivery is unavailable")
	}
	if s.prepare != nil && job.State.DeliveryText == "" {
		text, err := s.prepare(ctx, job)
		if err != nil {
			return err
		}
		if text == "" {
			return fmt.Errorf("empty reminder reply")
		}
		if err := s.SaveReply(ctx, job, text); err != nil {
			return err
		}
	}
	if err := s.CheckPending(job); err != nil {
		return err
	}
	return s.onJob(ctx, job)
}

func (s *CronService) deferRetry(ctx context.Context, job *CronJob, cause error) error {
	unlock, err := s.lockForUpdate(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	i := s.occurrenceLocked(job)
	if i < 0 {
		return nil
	}
	jobs := slices.Clone(s.store.Jobs)
	j := cloneJob(jobs[i])
	delay := max(int64(1000), 2*j.State.RetryDelayMs)
	j.State.RetryDelayMs = min(delay, (5 * time.Minute).Milliseconds())
	j.State.RetryAtMs = time.Now().UnixMilli() + j.State.RetryDelayMs
	j.State.LastError = cause.Error()
	jobs[i] = j
	return s.saveLocked(jobs)
}

func (s *CronService) finishOccurrence(ctx context.Context, job *CronJob, record CronRunRecord) error {
	unlock, err := s.lockForUpdate(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	i := s.occurrenceLocked(job)
	if i < 0 {
		return nil
	}
	jobs := slices.Clone(s.store.Jobs)
	j := cloneJob(jobs[i])
	if j.DeleteAfterRun && j.Schedule.Kind == "at" && record.Status != "failed" {
		return s.saveLocked(slices.Delete(jobs, i, i+1))
	}
	history := append(j.State.RunHistory, record)
	j.State = CronJobState{LastRunAtMs: &record.RunAtMs, LastStatus: record.Status, LastError: record.Error, RunHistory: history[max(0, len(history)-maxRunHistory):]}
	j.UpdatedAtMs = record.RunAtMs
	next, err := nextRun(j.Schedule, time.Now())
	if record.Status == "failed" || err != nil || j.Schedule.Kind == "at" {
		j.Enabled = false
	} else {
		j.State.NextRunAtMs = &next
	}
	jobs[i] = j
	return s.saveLocked(jobs)
}
