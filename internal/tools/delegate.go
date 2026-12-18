package tools

import (
	"context"
	"strings"
	"time"

	"ageage/internal/policy"
)

type DelegateRequest struct {
	Task          string   `json:"task"`
	Tier          string   `json:"tier"`
	Tools         []string `json:"tools"`
	MaxIterations int      `json:"max_iterations"`
}

// DelegateFunc runs a child with inherited authorization and its own dispatcher.
type DelegateFunc func(context.Context, DelegateRequest) (string, error)

func NewDelegate(delegate DelegateFunc) policy.Tool {
	meta := policy.ToolMeta{Name: "delegate", ReadOnly: true, Risk: policy.High, Timeout: 5 * time.Minute}
	return tool[DelegateRequest]{meta, "Delegate an independent task to a child agent with inherited permissions.",
		object(schema{"task": nonempty(), "tier": nonempty(), "tools": array(nonempty(), 100), "max_iterations": integer(1, 20)}, "task"),
		func(ctx context.Context, args DelegateRequest) (policy.ToolResult, error) {
			if strings.TrimSpace(args.Task) == "" {
				return policy.ToolResult{}, fail(policy.InvalidArgs, "The task must contain text.")
			}
			if delegate == nil {
				return policy.ToolResult{}, fail(policy.PermissionDenied, "Delegation is unavailable.")
			}
			if args.MaxIterations == 0 {
				args.MaxIterations = 10
			}
			text, err := delegate(ctx, args)
			return policy.ToolResult{Text: text}, err
		}}
}
