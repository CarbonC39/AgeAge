package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"ageage/internal/cron"
	"ageage/internal/ctl"
	"ageage/internal/matrix"
	"ageage/internal/policy"
	"ageage/internal/runtime"
	"ageage/internal/store"

	"github.com/google/uuid"
)

func (a *application) executeJob(ctx context.Context, job store.Job) (text string, err error) {
	defer func() {
		if err != nil {
			err = a.cronFailure(err)
		}
	}()
	s, release, err := a.lease()
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, seconds(positive(s.cfg.Cron.TimeoutSec, 300)))
	defer cancel()
	var target cron.TargetPayload
	if err := json.Unmarshal([]byte(job.TargetPayload), &target); err != nil {
		return "", &policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: fmt.Sprintf("Invalid stored target for cron job %q: %v", job.ID, err)}
	}
	session, err := a.db.GetOrCreateActiveSession(ctx, job.RoomID, job.ThreadID)
	if err != nil {
		return "", err
	}
	scope := &executionScope{matrix: a.matrix != nil && job.RoomID != cliRoom, dispatch: policy.DispatchRequest{
		SessionID: session.ID, RoomID: job.RoomID, ThreadID: job.ThreadID, Cron: true, Unattended: true, RunID: uuid.NewString()}}
	ctx = withRunScope(ctx, scope)
	switch job.TargetKind {
	case "workflow":
		var args []byte
		if target.Args != nil {
			var encodeErr error
			args, encodeErr = json.Marshal(target.Args)
			if encodeErr != nil {
				return "", encodeErr
			}
		}
		text, err = a.runWorkflow(ctx, s, target.Target, string(args))
	case "task":
		result, runErr := s.runtime.RunTurn(ctx, runtime.TurnRequest{SessionID: session.ID, Text: target.Target, Cron: true, Unattended: true})
		text, err = result.Text, runErr
	default:
		return "", &policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: fmt.Sprintf("Unknown target kind %q for cron job %q.", job.TargetKind, job.ID)}
	}
	text = a.secrets.scrub(text)
	limit := positive(s.cfg.Cron.MaxOutput, 8192)
	runes := []rune(text)
	if len(runes) > limit {
		marker := []rune("\n[Output truncated.]")
		if limit < len(marker) {
			marker = []rune("…")
		}
		text = string(runes[:limit-len(marker)]) + string(marker)
	}
	return text, err
}

func (a *application) cronFailure(err error) *policy.ErrorEnvelope {
	failure := runtime.RunFailure(err)
	var api *ctl.APIError
	if errors.As(err, &api) {
		failure = policy.ErrorEnvelope{Category: api.Code, Message: api.Message, Retryable: api.Retryable}
	}
	if failure.Category == policy.Internal {
		a.report("cron", err)
	}
	failure.Message = a.secrets.scrub(failure.Message)
	failure.Hint = a.secrets.scrub(failure.Hint)
	return &failure
}

func (a *application) deliverJob(job store.Job, text string, err error) {
	if a.matrix == nil || job.RoomID == cliRoom || a.ctx.Err() != nil {
		return
	}
	var errText string
	if err != nil {
		errText = a.secrets.scrub(cron.FailureText(runtime.RunFailure(err)))
	}
	msg := matrix.FormatCronDelivery(a.secrets.scrub(job.Name), text, errText)
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	if _, err := a.matrix.SendFormatted(ctx, job.RoomID, job.ThreadID, "", uuid.NewString(), msg); err != nil && a.ctx.Err() == nil {
		a.report("cron delivery", fmt.Errorf("deliver job %q: %w", job.ID, err))
	}
}

type jobView struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Enabled    bool           `json:"enabled"`
	Paused     bool           `json:"paused"`
	Kind       string         `json:"kind"`
	Schedule   string         `json:"schedule"`
	Timezone   string         `json:"timezone"`
	TargetType string         `json:"target_type"`
	Target     string         `json:"target"`
	Args       map[string]any `json:"args"`
	RoomID     string         `json:"room_id"`
	ThreadID   string         `json:"thread_id"`
	OwnerID    string         `json:"owner_id"`
	SessionID  string         `json:"session_id"`
	NextRunAt  *time.Time     `json:"next_run_at"`
	LastRunAt  *time.Time     `json:"last_run_at"`
	CreatedAt  *time.Time     `json:"created_at"`
	UpdatedAt  *time.Time     `json:"updated_at"`
	RecentRuns []jobRunView   `json:"recent_runs"`
}

type jobRunView struct {
	ID          string     `json:"id,omitempty"`
	RunID       string     `json:"run_id,omitempty"`
	JobID       string     `json:"job_id,omitempty"`
	ScheduledAt *time.Time `json:"scheduled_at"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	Status      string     `json:"status"`
	Trigger     string     `json:"trigger"`
	Summary     string     `json:"summary"`
	Error       string     `json:"error"`
}

func millisecondTime(ts int64) *time.Time {
	if ts == 0 {
		return nil
	}
	t := time.UnixMilli(ts).UTC()
	return &t
}

func (h controlHandler) jobRunView(run store.JobRun) jobRunView {
	trigger := "scheduled"
	if run.IdempotencyKey == "manual" {
		trigger = "manual"
	}
	return jobRunView{ID: fmt.Sprint(run.ID), ScheduledAt: millisecondTime(run.ScheduledAt), StartedAt: millisecondTime(run.StartedAt),
		FinishedAt: millisecondTime(run.FinishedAt), Status: run.Status, Trigger: trigger,
		Summary: h.secrets.scrub(run.Output), Error: h.secrets.scrub(run.ErrorText)}
}

func (h controlHandler) jobView(ctx context.Context, job store.Job, limit int) (jobView, error) {
	var payload cron.TargetPayload
	if err := json.Unmarshal([]byte(job.TargetPayload), &payload); err != nil {
		return jobView{}, err
	}
	if payload.Args == nil {
		payload.Args = map[string]any{}
	}
	payload.Args = h.scrubJobValue(payload.Args).(map[string]any)
	view := jobView{ID: job.ID, Name: h.secrets.scrub(job.Name), Enabled: job.Enabled, Paused: !job.Enabled,
		Kind: job.ScheduleKind, Schedule: job.ScheduleExpr, Timezone: job.Timezone, TargetType: job.TargetKind,
		Target: h.secrets.scrub(payload.Target), Args: payload.Args, RoomID: job.RoomID, ThreadID: job.ThreadID, OwnerID: job.OwnerID,
		NextRunAt: millisecondTime(job.NextRunAt), CreatedAt: millisecondTime(job.CreatedAt), UpdatedAt: millisecondTime(job.UpdatedAt),
		RecentRuns: []jobRunView{}}
	runs, err := h.db.ListJobRuns(ctx, job.ID, max(1, limit))
	if err != nil {
		return view, err
	}
	if len(runs) > 0 {
		view.LastRunAt = millisecondTime(runs[0].StartedAt)
	}
	for _, run := range runs[:min(limit, len(runs))] {
		view.RecentRuns = append(view.RecentRuns, h.jobRunView(run))
	}
	return view, nil
}

func (h controlHandler) ListCron(ctx context.Context, opts ctl.CronListOptions) (any, error) {
	jobs, err := h.db.ListJobs(ctx)
	if err != nil {
		return nil, h.operationError("cron", err)
	}
	views := make([]jobView, 0, len(jobs))
	for _, job := range jobs {
		if job.Enabled || opts.IncludePaused {
			view, err := h.jobView(ctx, job, opts.LimitRuns)
			if err != nil {
				return nil, h.operationError("cron", err)
			}
			views = append(views, view)
		}
	}
	return map[string]any{"jobs": views}, nil
}

var matrixRoomID = regexp.MustCompile(`^![^\s:]+(?::[^\s]+)?$`)

func (h controlHandler) UpsertCron(ctx context.Context, req ctl.CronUpsertRequest) (any, bool, error) {
	s := h.active.Load()
	if req.RoomID == "" {
		req.RoomID = cliRoom
	}
	if req.RoomID != cliRoom && (!matrixRoomID.MatchString(req.RoomID) ||
		(s.cfg.Matrix.Homeserver != "" && !slices.Contains(s.cfg.Matrix.Rooms, req.RoomID))) {
		return nil, false, apiError(400, "invalid_argument", "Invalid or unconfigured Matrix room.", false)
	}
	if req.OwnerID == "" && req.ID == "" {
		req.OwnerID = "cli"
	}
	if req.TargetType == "workflow" && s.workflowSources[workflowName(req.Target)] == nil {
		return nil, false, apiError(400, "invalid_argument", "Unknown workflow target.", false)
	}
	job, created, err := h.scheduler.Upsert(ctx, cron.Scope{RoomID: req.RoomID, ThreadID: req.ThreadID, OwnerID: req.OwnerID, Admin: true},
		cron.UpsertRequest{ID: req.ID, Name: strings.TrimSpace(req.Name), Schedule: req.Schedule, At: req.At, After: req.After,
			Timezone: req.Timezone, TargetType: req.TargetType, Target: req.Target, Args: req.Args, Enabled: req.Enabled})
	if err != nil {
		return nil, false, h.operationError("cron", err)
	}
	view, err := h.jobView(ctx, job, 0)
	return view, created, h.operationError("cron", err)
}

func (h controlHandler) SetCronPaused(ctx context.Context, id string, paused bool) (any, error) {
	action := "resume"
	if paused {
		action = "pause"
	}
	job, err := h.scheduler.Manage(ctx, id, action)
	if err != nil {
		return nil, h.operationError("cron", err)
	}
	view, err := h.jobView(ctx, job, 0)
	return view, h.operationError("cron", err)
}

func (h controlHandler) DeleteCron(ctx context.Context, id string) error {
	_, err := h.scheduler.Manage(ctx, id, "remove")
	return h.operationError("cron", err)
}

func (h controlHandler) RunCron(ctx context.Context, id string, req ctl.CronRunRequest) (any, error) {
	runCtx, done, err := h.requestContext(ctx)
	if err != nil {
		return nil, err
	}
	run, execute, err := h.scheduler.ClaimManual(runCtx, id)
	if err != nil {
		done()
		return nil, h.operationError("cron", err)
	}
	if req.Wait {
		defer done()
		run, err = execute(runCtx)
		if run.Status == "failed" || run.Status == "interrupted" {
			cause := runtime.RunFailure(err)
			failure := apiError(500, "cron_run_"+run.Status, h.secrets.scrub(run.ErrorText), cause.Retryable)
			failure.Details = map[string]any{"job_id": id, "run_id": fmt.Sprint(run.ID), "status": run.Status, "category": cause.Category}
			return nil, failure
		}
		if err != nil {
			return nil, h.operationError("cron", err)
		}
	} else {
		go func() {
			defer done()
			if _, err := execute(h.ctx); err != nil {
				h.report("cron", err)
			}
		}()
	}
	view := h.jobRunView(run)
	view.JobID, view.RunID, view.ID = id, view.ID, ""
	return view, nil
}

func (h controlHandler) scrubJobValue(value any) any {
	switch value := value.(type) {
	case string:
		return h.secrets.scrub(value)
	case map[string]any:
		clean := make(map[string]any, len(value))
		for key, item := range value {
			clean[h.secrets.scrub(key)] = h.scrubJobValue(item)
		}
		return clean
	case []any:
		clean := make([]any, len(value))
		for i, item := range value {
			clean[i] = h.scrubJobValue(item)
		}
		return clean
	default:
		return value
	}
}
