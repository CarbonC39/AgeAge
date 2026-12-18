package tools

import (
	"context"
	"encoding/json"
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
		object(schema{"question": nonempty(), "options": array(nonempty(), 8)}, "question"),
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

type Todo struct {
	Task   string `json:"task"`
	Status string `json:"status"`
}

type UpdateTodosFunc func(context.Context, []Todo) error

func NewUpdateTodos(update UpdateTodosFunc) policy.Tool {
	type args struct{ Todos []Todo }
	meta := policy.ToolMeta{Name: "update_todos", Risk: policy.Low, Idempotent: true}
	item := object(schema{"task": nonempty(), "status": choice("pending", "in_progress", "done")}, "task", "status")
	return tool[args]{meta, "Replace the current run's todo list.",
		object(schema{"todos": array(item, 32)}, "todos"),
		func(ctx context.Context, args args) (policy.ToolResult, error) {
			for _, todo := range args.Todos {
				if strings.TrimSpace(todo.Task) == "" {
					return policy.ToolResult{}, fail(policy.InvalidArgs, "Each task must contain text.")
				}
			}
			if update == nil {
				return policy.ToolResult{}, fail(policy.PermissionDenied, "Todo storage is unavailable.")
			}
			if err := update(ctx, args.Todos); err != nil {
				return policy.ToolResult{}, err
			}
			return policy.ToolResult{Text: "Todo list updated."}, nil
		}}
}

// Dispatch adds trusted scope and makes implicit filesystem paths visible to the
// dispatcher's path rules before invoking the standard policy pipeline.
func Dispatch(ctx context.Context, dispatcher *policy.ToolDispatcher, req policy.DispatchRequest) (policy.ToolResult, error) {
	ctx = WithScope(ctx, Scope{
		SessionID: req.SessionID, RoomID: req.RoomID, ThreadID: req.ThreadID, RunID: req.RunID,
		Unattended: req.Unattended || req.Cron,
	})
	if req.Tool == "grep" || req.Tool == "glob" || req.Tool == "bash" {
		var args map[string]json.RawMessage
		if json.Unmarshal([]byte(req.Args), &args) == nil && args != nil {
			field := "path"
			if req.Tool == "bash" {
				field = "cwd"
			}
			if _, set := args[field]; !set && json.Valid([]byte(req.Args)) {
				// Append to the original JSON so duplicate keys still reach the dispatcher.
				prefix := strings.TrimSpace(req.Args)
				prefix = strings.TrimSpace(prefix[:len(prefix)-1])
				if len(args) > 0 {
					prefix += ","
				}
				req.Args = prefix + `"` + field + `":"."}`
			}
		}
	}
	return dispatcher.Dispatch(ctx, req)
}
