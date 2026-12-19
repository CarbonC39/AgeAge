package tools

import (
	"context"
	"strings"
	"time"

	"ageage/internal/policy"
)

type AskUserFunc func(ctx context.Context, question string, options []string) (string, []string, error)

type askUserArgs struct {
	Question string
	Options  []string
}

func NewAskUser(ask AskUserFunc) policy.Tool {
	meta := policy.ToolMeta{Name: "ask_user", Risk: policy.Low, Timeout: 10 * time.Minute}
	return tool[askUserArgs]{meta, "Ask the user a question with optional choices.",
		object(schema{"question": described("Question to ask the user.", nonempty()), "options": described("Choices presented to the user.", array(nonempty(), 8))}, "question"),
		func(ctx context.Context, args askUserArgs) (policy.ToolResult, error) {
			if ask == nil || ScopeFromContext(ctx).Unattended {
				return policy.ToolResult{}, fail(policy.PermissionDenied, "User interaction is unavailable in this run.")
			}
			if strings.TrimSpace(args.Question) == "" {
				return policy.ToolResult{}, fail(policy.InvalidArgs, "The question must contain text.")
			}
			answer, refs, err := ask(ctx, args.Question, args.Options)
			return policy.ToolResult{Text: answer, Resources: refs}, err
		}}
}
