package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

type Job struct {
	ID, Name, ScheduleKind, ScheduleExpr, Timezone string
	NextRunAt                                      int64
	TargetKind, TargetPayload                      string
	RoomID, ThreadID, OwnerID                      string
	Enabled                                        bool
	CreatedAt, UpdatedAt                           int64
}

const jobColumns = "id, name, schedule_kind, schedule_expr, timezone, next_run_at, target_kind, target_payload, room_id, thread_id, owner_id, enabled, created_at, updated_at"

func scanJob(row scanner) (Job, error) {
	var j Job
	err := row.Scan(&j.ID, &j.Name, &j.ScheduleKind, &j.ScheduleExpr, &j.Timezone, &j.NextRunAt,
		&j.TargetKind, &j.TargetPayload, &j.RoomID, &j.ThreadID, &j.OwnerID, &j.Enabled, &j.CreatedAt, &j.UpdatedAt)
	return j, err
}

func (s *Store) CreateJob(ctx context.Context, j Job) (Job, error) {
	j.ID = defaultString(j.ID, uuid.NewString())
	j.Timezone = defaultString(j.Timezone, "Local")
	ts := now()
	return scanJob(s.db.QueryRowContext(ctx, `INSERT INTO jobs (`+jobColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING `+jobColumns,
		j.ID, j.Name, j.ScheduleKind, j.ScheduleExpr, j.Timezone, j.NextRunAt, j.TargetKind,
		j.TargetPayload, j.RoomID, j.ThreadID, j.OwnerID, j.Enabled, ts, ts))
}

func (s *Store) GetJob(ctx context.Context, id string) (Job, bool, error) {
	job, err := scanJob(s.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}

func (s *Store) ListJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+jobColumns+" FROM jobs ORDER BY name, id")
	return collect(rows, err, scanJob)
}

func (s *Store) UpdateJob(ctx context.Context, j Job) error {
	return requireChanged(s.db.ExecContext(ctx, `UPDATE jobs SET name = ?, schedule_kind = ?, schedule_expr = ?,
		timezone = ?, next_run_at = ?, target_kind = ?, target_payload = ?, room_id = ?, thread_id = ?,
		owner_id = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		j.Name, j.ScheduleKind, j.ScheduleExpr, defaultString(j.Timezone, "Local"), j.NextRunAt, j.TargetKind,
		j.TargetPayload, j.RoomID, j.ThreadID, j.OwnerID, j.Enabled, now(), j.ID))
}

func (s *Store) DeleteJob(ctx context.Context, id string) error {
	return requireChanged(s.db.ExecContext(ctx, "DELETE FROM jobs WHERE id = ?", id))
}

func (s *Store) DueJobs(ctx context.Context, at int64) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE enabled = 1 AND next_run_at <= ? ORDER BY next_run_at, id", at)
	return collect(rows, err, scanJob)
}

type JobRun struct {
	ID, ScheduledAt, StartedAt, FinishedAt int64
	JobID, IdempotencyKey, Status          string
	Output, ErrorText                      string
}

const jobRunColumns = "id, job_id, scheduled_at, idempotency_key, status, output, error_text, started_at, finished_at"

func scanJobRun(row scanner) (JobRun, error) {
	var run JobRun
	err := row.Scan(&run.ID, &run.JobID, &run.ScheduledAt, &run.IdempotencyKey, &run.Status,
		&run.Output, &run.ErrorText, &run.StartedAt, &run.FinishedAt)
	return run, err
}

// ClaimJobRun returns claimed=false for a duplicate slot or an already running job.
func (s *Store) ClaimJobRun(ctx context.Context, jobID string, scheduledAt int64, idempotencyKey string) (run JobRun, claimed bool, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM jobs WHERE id = ?)", jobID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		var err error
		run, err = scanJobRun(tx.QueryRowContext(ctx, `INSERT INTO job_runs(job_id, scheduled_at, idempotency_key, status, started_at)
			SELECT ?, ?, ?, 'running', ? WHERE NOT EXISTS(SELECT 1 FROM job_runs WHERE job_id = ? AND status = 'running')
			ON CONFLICT(job_id, scheduled_at) DO NOTHING RETURNING `+jobRunColumns,
			jobID, scheduledAt, idempotencyKey, now(), jobID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		claimed = err == nil
		return err
	})
	if err != nil {
		return JobRun{}, false, err
	}
	return run, claimed, nil
}

func (s *Store) FinishJobRun(ctx context.Context, id int64, status, output, errorText string) error {
	switch status {
	case "succeeded", "failed", "interrupted":
	default:
		return errors.New("invalid terminal job run status")
	}
	return requireChanged(s.db.ExecContext(ctx, `UPDATE job_runs SET status = ?, output = ?, error_text = ?,
		finished_at = ? WHERE id = ? AND status = 'running'`, status, output, errorText, now(), id))
}

// ListJobRuns returns newest scheduled runs first. A nonpositive limit returns all.
func (s *Store) GetJobRun(ctx context.Context, id int64) (JobRun, error) {
	return scanJobRun(s.db.QueryRowContext(ctx, "SELECT "+jobRunColumns+" FROM job_runs WHERE id = ?", id))
}

func (s *Store) ListJobRuns(ctx context.Context, jobID string, limit int) ([]JobRun, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+jobRunColumns+
		" FROM job_runs WHERE job_id = ? ORDER BY scheduled_at DESC LIMIT ?", jobID, limit)
	return collect(rows, err, scanJobRun)
}
