package cron

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"ageage/internal/policy"
	"ageage/internal/store"
)

type Executor func(context.Context, store.Job) (string, error)
type Deliver func(store.Job, string, error)

type Scheduler struct {
	Store    *store.Store
	Executor Executor
	Deliver  Deliver
	CatchUp  bool

	mu      sync.Mutex
	running map[string]bool
	wake    chan struct{}
}

func NewScheduler(database *store.Store, execute Executor, deliver Deliver) *Scheduler {
	return &Scheduler{Store: database, Executor: execute, Deliver: deliver, wake: make(chan struct{}, 1)}
}

func InCronContext(ctx context.Context) bool { return policy.InScheduledRun(ctx) }

// Dispatch invokes the policy pipeline with any scheduled caller context.
func Dispatch(ctx context.Context, dispatcher *policy.ToolDispatcher, request policy.DispatchRequest) (policy.ToolResult, error) {
	return dispatcher.Dispatch(ctx, request)
}

// Run processes overdue work on startup and then checks each minute boundary.
func (s *Scheduler) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	cutoff := time.Now().Truncate(time.Minute)
	for {
		now := time.Now()
		prepareErr, readErr := s.tick(ctx, now, cutoff, workers.Go)
		if prepareErr != nil && ctx.Err() == nil {
			slog.Warn("Could not prepare cron jobs", "error", prepareErr)
		}
		next := now.Truncate(time.Minute).Add(time.Minute)
		if readErr == nil {
			cutoff = time.UnixMilli(now.UnixMilli())
			var jobs []store.Job
			jobs, readErr = s.Store.ListJobs(ctx)
			for _, job := range jobs {
				due := time.UnixMilli(job.NextRunAt)
				if job.Enabled && due.After(now) && due.Before(next) {
					next = due
				}
			}
		}
		if readErr != nil && ctx.Err() == nil {
			slog.Warn("Could not read cron jobs", "error", readErr)
			next = time.Now().Add(5 * time.Second)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		case <-s.wake:
			timer.Stop()
		}
	}
}

// Tick checks due jobs at the supplied time and waits for dispatched work.
func (s *Scheduler) Tick(ctx context.Context, now time.Time) error {
	var workers sync.WaitGroup
	defer workers.Wait()
	prepareErr, readErr := s.tick(ctx, now, now.Truncate(time.Minute), workers.Go)
	return errors.Join(prepareErr, readErr)
}

func (s *Scheduler) tick(ctx context.Context, now, cutoff time.Time, launch func(func())) (prepareErr, readErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	jobs, err := s.Store.DueJobs(ctx, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	var failures error
	for _, job := range jobs {
		if s.running[job.ID] {
			continue
		}
		slot, err := s.prepare(ctx, job, now, cutoff)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("schedule job %q: %w", job.ID, err))
			continue
		}
		if slot.ID == 0 {
			continue
		}
		s.markRunning(job.ID)
		launch(func() {
			defer s.release(job.ID)
			_, _ = s.execute(ctx, job, slot)
		})
	}
	return failures, nil
}

func (s *Scheduler) prepare(ctx context.Context, job store.Job, now, cutoff time.Time) (store.JobRun, error) {
	slot := time.UnixMilli(job.NextRunAt)
	updated := job
	switch job.ScheduleKind {
	case "once":
		updated.Enabled = false
		updated.NextRunAt = 0
	case "cron":
		schedule, err := ParseSchedule(job.ScheduleExpr, job.Timezone, now)
		if err != nil {
			return store.JobRun{}, err
		}
		updated.NextRunAt = schedule.Next(now).UnixMilli()
		earliest := cutoff
		if s.CatchUp {
			earliest = now.Add(-7 * 24 * time.Hour)
		}
		if slot.Before(earliest) {
			slot = schedule.Next(earliest.Add(-time.Nanosecond))
		}
		for next := schedule.Next(slot); !next.IsZero() && !next.After(now); next = schedule.Next(slot) {
			slot = next
		}
	default:
		return store.JobRun{}, fmt.Errorf("unknown schedule kind %q", job.ScheduleKind)
	}
	var run store.JobRun
	if !slot.After(now) && (!slot.Before(cutoff) || (s.CatchUp && !slot.Before(now.Add(-7*24*time.Hour)))) {
		var err error
		run, _, err = s.claim(ctx, job.ID, slot.UnixMilli())
		if err != nil {
			return store.JobRun{}, err
		}
		if run.ID == 0 {
			previous, err := s.Store.ListJobRuns(ctx, job.ID, 0)
			if err != nil {
				return run, err
			}
			for _, entry := range previous {
				if entry.Status == "running" {
					return run, nil
				}
			}
		}
	}
	if err := s.Store.UpdateJob(ctx, updated); err != nil {
		if run.ID != 0 {
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			err = errors.Join(err, s.Store.FinishJobRun(finishCtx, run.ID, "interrupted", "", err.Error()))
		}
		return store.JobRun{}, err
	}
	return run, nil
}

func (s *Scheduler) markRunning(id string) {
	if s.running == nil {
		s.running = make(map[string]bool)
	}
	s.running[id] = true
}

func (s *Scheduler) release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, id)
	s.Notify()
}

func (s *Scheduler) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Scheduler) SetCatchUp(enabled bool) {
	s.mu.Lock()
	s.CatchUp = enabled
	s.mu.Unlock()
	s.Notify()
}

func (s *Scheduler) RunningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

func (s *Scheduler) claim(ctx context.Context, id string, slot int64) (store.JobRun, bool, error) {
	return s.Store.ClaimJobRun(ctx, id, slot, fmt.Sprintf("%s/%d", id, slot))
}

// RunNow uses the same overlap guard as the automatic scheduler.
func (s *Scheduler) RunNow(ctx context.Context, id string) (string, error) {
	if InCronContext(ctx) {
		return "", cronDenied()
	}
	s.mu.Lock()
	job, found, err := s.Store.GetJob(ctx, id)
	if err != nil || !found {
		s.mu.Unlock()
		if err == nil {
			err = store.ErrNotFound
		}
		return "", err
	}
	return s.runNowLocked(ctx, job)
}

func (s *Scheduler) runNowLocked(ctx context.Context, job store.Job) (string, error) {
	run, err := s.claimManualLocked(ctx, job)
	if err != nil {
		return "", err
	}
	defer s.release(job.ID)
	return s.execute(ctx, job, run)
}

// ClaimManual reserves a job run before returning it to the control plane.
// The caller must execute the returned function exactly once.
func (s *Scheduler) ClaimManual(ctx context.Context, id string) (store.JobRun, func(context.Context) (store.JobRun, error), error) {
	s.mu.Lock()
	job, found, err := s.Store.GetJob(ctx, id)
	if err != nil || !found {
		s.mu.Unlock()
		if err == nil {
			err = store.ErrNotFound
		}
		return store.JobRun{}, nil, err
	}
	run, err := s.claimManualLocked(ctx, job)
	if err != nil {
		return store.JobRun{}, nil, err
	}
	return run, func(ctx context.Context) (store.JobRun, error) {
		defer s.release(id)
		_, execErr := s.execute(ctx, job, run)
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		finished, err := s.Store.GetJobRun(readCtx, run.ID)
		if err != nil {
			return run, errors.Join(err, execErr)
		}
		return finished, execErr
	}, nil
}

func (s *Scheduler) claimManualLocked(ctx context.Context, job store.Job) (store.JobRun, error) {
	if s.running[job.ID] {
		s.mu.Unlock()
		return store.JobRun{}, policy.ErrorEnvelope{Category: policy.Conflict, Message: "The job is already running."}
	}
	if caller, ok := policy.CallerScopeFromContext(ctx); ok && caller.SessionID != "" {
		sessions, err := s.Store.ListSessions(ctx, job.RoomID, job.ThreadID)
		if err != nil {
			s.mu.Unlock()
			return store.JobRun{}, err
		}
		for _, session := range sessions {
			if session.IsActive && session.ID == caller.SessionID {
				s.mu.Unlock()
				return store.JobRun{}, policy.ErrorEnvelope{Category: policy.Conflict, Message: "The job would wait on the current session."}
			}
		}
	}
	slot := time.Now().UnixMilli()
	if slot == job.NextRunAt {
		slot++
	}
	run, claimed, err := s.Store.ClaimJobRun(ctx, job.ID, slot, "manual")
	if err == nil && claimed {
		s.markRunning(job.ID)
	}
	s.mu.Unlock()
	if err != nil {
		return store.JobRun{}, err
	}
	if !claimed {
		return store.JobRun{}, policy.ErrorEnvelope{Category: policy.Conflict, Message: "The job already has a claimed run."}
	}
	return run, nil
}

func (s *Scheduler) execute(ctx context.Context, job store.Job, run store.JobRun) (string, error) {
	output, err := invoke(policy.WithScheduledRun(ctx), s.Executor, job)
	status, message := "succeeded", ""
	if err != nil {
		status, message = "failed", err.Error()
	}
	if ctx.Err() != nil {
		status = "interrupted"
		if err == nil {
			err = ctx.Err()
			message = err.Error()
		}
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = errors.Join(err, s.Store.FinishJobRun(finishCtx, run.ID, status, output, message))
	if s.Deliver != nil {
		s.Deliver(job, output, err)
	}
	return output, err
}

func invoke(ctx context.Context, execute Executor, job store.Job) (output string, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("cron executor panicked")
		}
	}()
	if execute == nil {
		return "", errors.New("cron executor is unavailable")
	}
	return execute(ctx, job)
}
