package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ageage/internal/llm"
	"ageage/internal/policy"
)

func TestRunFailure(t *testing.T) {
	for _, tc := range []struct {
		err              error
		category, detail string
		retry            bool
	}{
		{&llm.HTTPError{StatusCode: 503, Body: "secret"}, "upstream_error", "503", true},
		{&llm.HTTPError{StatusCode: 429}, policy.RateLimited, "429", true},
		{&llm.HTTPError{StatusCode: 403}, "upstream_error", "403", false},
		{ErrContextLimit, "limit_exceeded", "context window", false},
		{context.Canceled, policy.Timeout, "canceled", false},
		{context.DeadlineExceeded, policy.Timeout, "timed out", true},
		{policy.ErrorEnvelope{Category: policy.NotFound, Message: "missing"}, policy.NotFound, "missing", false},
		{&policy.ErrorEnvelope{Category: policy.Conflict, Message: "busy", Retryable: true}, policy.Conflict, "busy", true},
		{errors.New("secret"), policy.Internal, "daemon log", false},
	} {
		got := RunFailure(errors.Join(tc.err, errors.New("secret")))
		if got.Category != tc.category || !strings.Contains(got.Message, tc.detail) || got.Retryable != tc.retry || strings.Contains(got.Message, "secret") {
			t.Errorf("err=%T, got %+v", tc.err, got)
		}
	}
}

func TestResourceFailuresRetainNotices(t *testing.T) {
	db, session, _ := runtimeStore(t)
	db.SetStagedMaxBytes(1)
	run := (&Engine{store: db}).newRun(policy.DispatchRequest{SessionID: session.ID}, ProgressCallbacks{})
	run.vision.enabled = true
	_, resource := run.toolReply(t.Context(), llm.ToolCall{}, callOutcome{result: policy.ToolResult{
		Parts:     []policy.ImagePart{{Data: []byte("image"), MIMEType: "image/png"}},
		Resources: []string{"attachment:missing"},
	}})
	notice := messageText(resource.msg)
	if !strings.Contains(notice, "staging quota") || !strings.Contains(notice, "record not found") || !strings.Contains(notice, "retryable=false") {
		t.Fatalf("notices=%q", notice)
	}
}
