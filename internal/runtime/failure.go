package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"

	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/store"
)

// RunFailure preserves dispatched tool diagnostics and describes other failures
// without copying response bodies, request URLs, or local paths into a prompt.
func RunFailure(err error) policy.ErrorEnvelope {
	if err == nil {
		return policy.ErrorEnvelope{}
	}
	var pointer *policy.ErrorEnvelope
	var value policy.ErrorEnvelope
	var upstream *llm.HTTPError
	var response *llm.RequestError
	var path *fs.PathError
	switch {
	case errors.As(err, &pointer) && pointer != nil:
		return *pointer
	case errors.As(err, &value):
		return value
	case errors.Is(err, context.Canceled):
		return policy.ErrorEnvelope{Category: policy.Timeout, Message: "Run canceled."}
	case errors.Is(err, context.DeadlineExceeded):
		return policy.ErrorEnvelope{Category: policy.Timeout, Message: "Run timed out.", Retryable: true}
	case errors.As(err, &upstream):
		status := upstream.StatusCode
		category := "upstream_error"
		if status == http.StatusTooManyRequests {
			category = policy.RateLimited
		}
		return policy.ErrorEnvelope{Category: category, Message: fmt.Sprintf("LLM request failed with HTTP status %d.", status), Retryable: upstream.Retryable()}
	case errors.As(err, &response):
		return policy.ErrorEnvelope{Category: "upstream_error", Message: response.Description, Retryable: response.Retryable}
	case errors.Is(err, ErrSessionBusy):
		return policy.ErrorEnvelope{Category: policy.Conflict, Message: ErrSessionBusy.Error(), Retryable: true}
	case errors.Is(err, store.ErrNotFound):
		return policy.ErrorEnvelope{Category: policy.NotFound, Message: store.ErrNotFound.Error()}
	case errors.As(err, &path):
		return policy.ErrorEnvelope{Category: policy.Internal, Message: fmt.Sprintf("Filesystem operation %q failed.", path.Op)}
	}
	for _, limit := range []error{ErrTruncated, ErrRunTokens, ErrIterations, ErrContextLimit, ErrDelegateDepth, store.ErrStagedTooLarge, store.ErrStagedQuota} {
		if errors.Is(err, limit) {
			return policy.ErrorEnvelope{Category: "limit_exceeded", Message: limit.Error()}
		}
	}
	for _, cause := range []error{ErrRefusal, ErrEmptyResponse, ErrRepeatedTool} {
		if errors.Is(err, cause) {
			return policy.ErrorEnvelope{Category: "run_failed", Message: cause.Error(), Retryable: cause == ErrEmptyResponse}
		}
	}
	return policy.ErrorEnvelope{Category: policy.Internal, Message: "Internal error. Check the daemon log for details."}
}

func failureNotice(err error) string {
	failure := RunFailure(err)
	return fmt.Sprintf("%s (category=%s, retryable=%t)", failure.Message, failure.Category, failure.Retryable)
}
