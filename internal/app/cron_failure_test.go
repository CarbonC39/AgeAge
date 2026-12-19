package app

import (
	"context"
	"strings"
	"testing"

	"ageage/internal/llm"
	"ageage/internal/policy"
)

func TestCronFailurePreservesRetryAndScrubs(t *testing.T) {
	a := &application{}
	const secret = "credential-value"
	a.secrets.add(secret)
	for _, tc := range []struct {
		err      error
		category string
		retry    bool
	}{
		{context.DeadlineExceeded, policy.Timeout, true},
		{context.Canceled, policy.Timeout, false},
		{&llm.HTTPError{StatusCode: 429, Body: secret}, policy.RateLimited, true},
		{&policy.ErrorEnvelope{Category: policy.Conflict, Retryable: true, Message: "busy " + secret, Hint: secret}, policy.Conflict, true},
		{apiError(404, "not_found", "workflow missing", false), "not_found", false},
	} {
		failure := a.cronFailure(tc.err)
		if failure.Category != tc.category || failure.Retryable != tc.retry || failure.Message == "" || strings.Contains(failure.Message+failure.Hint, secret) {
			t.Fatalf("unexpected failure: %#v", failure)
		}
	}
}
