package workflow

import (
	"context"
	"testing"

	"ageage/internal/policy"
)

func TestAttemptRetainsToolFailureAndRetryRespectsIt(t *testing.T) {
	for _, test := range []struct {
		failure error
		want    string
		calls   int
	}{
		{&policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "denied"}, `["permission_denied",false,"denied"]`, 1},
		{policy.ErrorEnvelope{Category: policy.Timeout, Retryable: true, Message: "slow"}, `["timeout",true,"slow"]`, 2},
	} {
		calls := 0
		engine := &Engine{
			IsIdempotent: func(context.Context, string, map[string]any) bool { return true },
			CallTool: func(context.Context, string, map[string]any) (any, error) {
				calls++
				return nil, test.failure
			},
		}
		out, err := engine.RunSource(t.Context(), "test.star", []byte(`def run(input):
    result = attempt(retry, tool, "example", times=2, backoff=0)
    return [result.category, result.retryable, result.error]
`), "", Limits{})
		if err != nil || calls != test.calls || out != test.want {
			t.Fatalf("out=%q calls=%d err=%v", out, calls, err)
		}
	}
}
