package workflow

import (
	"context"
	"errors"
	"sync"
)

var errTokenLimit = errors.New("workflow run token limit reached")

type modelBudgetKey struct{}

type modelBudget struct {
	mu        sync.Mutex
	remaining int
}

// ReserveModelTokens limits in-flight requests against the workflow's shared
// model budget. The host settles the reservation with the actual total usage.
func ReserveModelTokens(ctx context.Context, prompt, output int) (int, func(int) error, error) {
	budget, _ := ctx.Value(modelBudgetKey{}).(*modelBudget)
	if budget == nil {
		return output, func(int) error { return nil }, nil
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	available := budget.remaining - prompt
	if available <= 0 {
		return 0, nil, errTokenLimit
	}
	if output <= 0 {
		output = 4096
	}
	output = min(output, available)
	reserved := prompt + output
	budget.remaining -= reserved
	return output, func(used int) error {
		budget.mu.Lock()
		defer budget.mu.Unlock()
		budget.remaining += reserved - used
		if budget.remaining < 0 {
			return errTokenLimit
		}
		return nil
	}, nil
}
