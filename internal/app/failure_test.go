package app

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"ageage/internal/ctl"
	"ageage/internal/llm"
	"ageage/internal/policy"
)

func TestPublicFailureDetails(t *testing.T) {
	a := &application{log: slog.New(slog.DiscardHandler)}
	a.secrets.add("test-secret")
	err := &llm.HTTPError{StatusCode: 503, Body: "private provider body"}
	var api *ctl.APIError
	if !errors.As((controlHandler{a}).operationError("run", err), &api) || api.Status != 502 || !api.Retryable || !strings.Contains(api.Message, "503") || strings.Contains(api.Message, "private") {
		t.Fatalf("unexpected failure: %+v", api)
	}
	cb := matrixCallbacks{a}
	for _, input := range []error{err, policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: "bad test-secret"}} {
		text := cb.requestError(input).Error()
		if !strings.Contains(text, "retryable=") || strings.Contains(text, "test-secret") || strings.Contains(text, "private") {
			t.Fatalf("unexpected Matrix details: %s", text)
		}
	}
}
