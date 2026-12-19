package cron

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ageage/internal/policy"
	"ageage/internal/store"
)

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	database, err := store.Open(filepath.Join(dir, "jobs.db"), filepath.Join(dir, "staged"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestInvalidSchedules(t *testing.T) {
	for _, expr := range []string{"0 0 31 2 *", "@every 30m"} {
		if _, err := ParseSchedule(expr, "UTC", time.Now()); err == nil {
			t.Errorf("accepted %q", expr)
		}
	}
	if _, err := ParseSchedule("@daily", "UTC", time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestAfterPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	database := openStore(t, dir)
	scheduler := NewScheduler(database, nil, nil)
	ctx := WithScope(t.Context(), Scope{RoomID: "room", OwnerID: "owner"})
	result, err := scheduler.Tools()[1].Execute(ctx, json.RawMessage(`{"name":"test","after":"30m","task":"Example task"}`))
	if err != nil {
		t.Fatal(err)
	}
	var job store.Job
	if err := json.Unmarshal([]byte(result.Text), &job); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := openStore(t, dir)
	saved, found, err := restarted.GetJob(ctx, job.ID)
	if err != nil || !found || saved.NextRunAt != job.NextRunAt || time.Until(time.UnixMilli(saved.NextRunAt)) < 29*time.Minute {
		t.Fatalf("unexpected stored job: %+v, found=%v, err=%v", saved, found, err)
	}
}

func TestIdempotentClaimAndCatchUp(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 8, 30, 0, time.UTC)
	database := openStore(t, t.TempDir())
	ctx := t.Context()
	job, err := database.CreateJob(ctx, store.Job{Name: "test", ScheduleKind: "cron", ScheduleExpr: "*/5 * * * *", Timezone: "UTC", NextRunAt: now.Add(-9 * 24 * time.Hour).UnixMilli(), TargetKind: "task", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	scheduler := NewScheduler(database, func(context.Context, store.Job) (string, error) { calls.Add(1); return "done", nil }, nil)
	scheduler.CatchUp = true
	if err := scheduler.Tick(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.Tick(ctx, now); err != nil {
		t.Fatal(err)
	}
	slot := now.Truncate(5 * time.Minute).UnixMilli()
	if _, claimed, err := database.ClaimJobRun(ctx, job.ID, slot, "duplicate"); err != nil || claimed {
		t.Fatalf("claimed=%v, err=%v", claimed, err)
	}
	runs, err := database.ListJobRuns(ctx, job.ID, 0)
	if err != nil || calls.Load() != 1 || len(runs) != 1 || runs[0].ScheduledAt != slot {
		t.Fatalf("runs=%+v, calls=%d, err=%v", runs, calls.Load(), err)
	}
}

func TestOverlapAndRecursiveDenial(t *testing.T) {
	database := openStore(t, t.TempDir())
	now := time.Now().Truncate(time.Minute)
	job, err := database.CreateJob(t.Context(), store.Job{Name: "test", ScheduleKind: "once", NextRunAt: now.UnixMilli(), TargetKind: "task", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce atomic.Bool
	unblock := func() {
		if releaseOnce.CompareAndSwap(false, true) {
			close(release)
		}
	}
	defer unblock()
	scheduler := NewScheduler(database, nil, nil)
	scheduler.Executor = func(ctx context.Context, job store.Job) (string, error) {
		close(started)
		if !InCronContext(ctx) {
			t.Error("executor lacks cron context")
		}
		for _, tool := range scheduler.Tools() {
			_, err := tool.Execute(ctx, json.RawMessage(`{}`))
			var envelope policy.ErrorEnvelope
			if !errors.As(err, &envelope) || envelope.Category != policy.PermissionDenied {
				t.Errorf("%s: %v", tool.Name(), err)
			}
		}
		if _, err := scheduler.RunNow(ctx, job.ID); err == nil {
			t.Error("recursive run succeeded")
		}
		<-release
		return "", nil
	}
	done := make(chan error, 1)
	go func() { done <- scheduler.Tick(t.Context(), now) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduled run did not start")
	}
	if _, err := scheduler.RunNow(t.Context(), job.ID); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("unexpected manual overlap result: %v", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	saved, _, err := database.GetJob(t.Context(), job.ID)
	if err != nil || saved.Enabled {
		t.Fatalf("one-shot job remains enabled: %+v, %v", saved, err)
	}
}

func TestRejectSameSessionManualWait(t *testing.T) {
	database := openStore(t, t.TempDir())
	session, err := database.GetOrCreateActiveSession(t.Context(), "room", "thread")
	if err != nil {
		t.Fatal(err)
	}
	job, err := database.CreateJob(t.Context(), store.Job{Name: "test", ScheduleKind: "once", TargetKind: "task", RoomID: "room", ThreadID: "thread"})
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewScheduler(database, nil, nil)
	ctx := WithScope(t.Context(), Scope{SessionID: session.ID})
	if _, err := scheduler.RunNow(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "current session") {
		t.Fatalf("unexpected manual result: %v", err)
	}
}

type approvalTool struct{ cronTool }

func (approvalTool) Name() string { return "approval_test" }
func (approvalTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{Name: "approval_test", Risk: policy.High}
}

func TestCronDispatchDeniesApproval(t *testing.T) {
	scheduler := NewScheduler(nil, nil, nil)
	dispatcher, err := policy.NewToolDispatcher(policy.Config{
		PolicyVersion: "test",
		ParseArgs:     func(raw string) (json.RawMessage, error) { return json.RawMessage(raw), nil },
		Rules:         []policy.Rule{{Tool: "approval_test", Action: policy.Ask}},
	}, append(scheduler.Tools(), approvalTool{})...)
	if err != nil {
		t.Fatal(err)
	}
	ctx := policy.WithScheduledRun(t.Context())
	_, err = dispatcher.Dispatch(ctx, policy.DispatchRequest{Tool: "cron_upsert", Args: `{}`})
	var envelope *policy.ErrorEnvelope
	if !errors.As(err, &envelope) || envelope.Category != policy.PermissionDenied {
		t.Fatalf("unexpected cron dispatch result: %v", err)
	}
	_, err = dispatcher.Dispatch(ctx, policy.DispatchRequest{Tool: "approval_test", Args: `{}`})
	if !errors.As(err, &envelope) || envelope.Category != policy.ApprovalDenied || !strings.Contains(envelope.Message, "unattended") {
		t.Fatalf("unexpected approval result: %v", err)
	}
}

func TestRunSurvivesBadJob(t *testing.T) {
	db := openStore(t, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Now()
	bad := store.Job{Name: "bad", ScheduleKind: "cron", ScheduleExpr: "invalid", Timezone: "UTC", NextRunAt: now.Add(-time.Second).UnixMilli(), TargetKind: "task", Enabled: true}
	if _, err := db.CreateJob(ctx, bad); err != nil {
		t.Fatal(err)
	}
	good := store.Job{Name: "good", ScheduleKind: "once", NextRunAt: now.Add(200 * time.Millisecond).UnixMilli(), TargetKind: "task", Enabled: true}
	if _, err := db.CreateJob(ctx, good); err != nil {
		t.Fatal(err)
	}
	ran := make(chan string, 1)
	s := NewScheduler(db, func(_ context.Context, j store.Job) (string, error) { ran <- j.Name; return "", nil }, nil)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case name := <-ran:
		if name != "good" {
			t.Fatalf("ran %q", name)
		}
	case err := <-done:
		t.Fatalf("scheduler exited: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("healthy job did not run")
	}
	cancel()
	<-done
}

func TestClaimManualReturnsPersistedFailure(t *testing.T) {
	database := openStore(t, t.TempDir())
	executionErr := errors.New("test job failed")
	scheduler := NewScheduler(database, func(context.Context, store.Job) (string, error) { return "partial output", executionErr }, nil)
	ctx := WithScope(t.Context(), Scope{RoomID: "room", OwnerID: "owner"})
	result, err := scheduler.Tools()[1].Execute(ctx, json.RawMessage(`{"name":"failure","after":"30m","task":"Example task"}`))
	if err != nil {
		t.Fatal(err)
	}
	var job store.Job
	if err := json.Unmarshal([]byte(result.Text), &job); err != nil {
		t.Fatal(err)
	}
	queued, execute, err := scheduler.ClaimManual(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	finished, err := execute(ctx)
	if !errors.Is(err, executionErr) || finished.ID != queued.ID || finished.Status != "failed" || finished.ErrorText != executionErr.Error() {
		t.Fatalf("finished=%+v error=%v", finished, err)
	}
}
