package cron

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ageage/internal/policy"
	"ageage/internal/store"
)

func TestTickReportsPanicWithoutPayload(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	db := openStore(t, t.TempDir())
	job, err := db.CreateJob(t.Context(), store.Job{
		Name: "panic", ScheduleKind: "once", NextRunAt: now.UnixMilli(), TargetKind: "task", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(db, func(context.Context, store.Job) (string, error) {
		panic("credential-value")
	}, nil)
	err = s.Tick(t.Context(), now)
	var failure *policy.ErrorEnvelope
	if !errors.As(err, &failure) || failure.Category != policy.Internal || failure.Retryable || failure.Hint == "" {
		t.Fatalf("tick error = %#v", err)
	}
	runs, err := db.ListJobRuns(t.Context(), job.ID, 0)
	if err != nil || len(runs) != 1 || runs[0].Status != "failed" {
		t.Fatalf("runs=%+v, err=%v", runs, err)
	}
	message := runs[0].ErrorText
	for _, detail := range []string{job.ID, "panicked", "string", "failure_test.go:", "category=internal", "retryable=false"} {
		if !strings.Contains(message, detail) {
			t.Fatalf("missing %q from %q", detail, message)
		}
	}
	if strings.Contains(message, "credential-value") || s.RunningCount() != 0 {
		t.Fatalf("bad panic recovery: %q", message)
	}
}

func TestFailureText(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.Canceled, "category=timeout, retryable=false"},
		{context.DeadlineExceeded, "category=timeout, retryable=true"},
		{policy.ErrorEnvelope{Message: "already running", Category: policy.Conflict}, "already running (category=conflict, retryable=false)"},
		{&policy.ErrorEnvelope{Message: "wait", Category: policy.RateLimited, Retryable: true}, "wait (category=rate_limited, retryable=true)"},
	} {
		if got := FailureText(tc.err); !strings.Contains(got, tc.want) {
			t.Errorf("FailureText = %q, want %q", got, tc.want)
		}
	}
}
