package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"ageage/internal/policy"
)

type controlTool struct {
	name, description string
	schema            json.RawMessage
	meta              policy.ToolMeta
	execute           func(context.Context, *toolContext, json.RawMessage) (policy.ToolResult, error)
}

func (t controlTool) Name() string        { return t.name }
func (t controlTool) Description() string { return t.description }
func (t controlTool) Parameters() any     { return t.schema }
func (t controlTool) Meta() policy.ToolMeta {
	meta := t.meta
	meta.Name = t.name
	return meta
}

func (t controlTool) Execute(ctx context.Context, raw json.RawMessage) (policy.ToolResult, error) {
	caller, ok := ctx.Value(toolContextKey{}).(*toolContext)
	if !ok {
		return policy.ToolResult{}, &policy.ErrorEnvelope{Category: policy.Internal, Message: "Missing runtime tool context."}
	}
	return t.execute(ctx, caller, raw)
}

const OpenPackToolName = "open_pack"

// DelegateTool is mounted by the delegate pack.
func DelegateTool() policy.Tool { return newDelegateTool() }

var packLoader = controlTool{
	name: OpenPackToolName, description: "Open an on-demand tool pack, skill, or workflow.",
	meta:   policy.ToolMeta{ReadOnly: true, Idempotent: true, Risk: policy.Low},
	schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","minLength":1,"description":"Name of the pack, skill, or workflow to open."}}}`),
	execute: func(ctx context.Context, caller *toolContext, raw json.RawMessage) (policy.ToolResult, error) {
		var args struct {
			Name string `json:"name"`
		}
		if err := decodeControl(raw, &args); err != nil || strings.TrimSpace(args.Name) == "" {
			return policy.ToolResult{}, invalidControl("Provide one pack name.")
		}
		catalog, id := caller.run.engine.packs, caller.run.scope.SessionID
		if caller.run.depth > 0 {
			opened, err := catalog.sessionPacks(ctx, id)
			if err != nil {
				return policy.ToolResult{}, err
			}
			name := strings.TrimSpace(args.Name)
			required := catalog.skills[strings.TrimPrefix(name, "skill:")].Requires
			if catalog.onDemand[name] != nil {
				required = []string{name}
			}
			for _, pack := range required {
				if catalog.always[pack] == nil && !slices.Contains(opened, pack) {
					return policy.ToolResult{}, &policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "The parent has not opened a required pack."}
				}
			}
		}
		outcome, err := catalog.OpenPack(ctx, id, args.Name)
		if err != nil {
			var classified *policy.ErrorEnvelope
			if errors.As(err, &classified) {
				caller.effect.category = classified.Category
			}
			return policy.ToolResult{}, err
		}
		caller.effect.skill, caller.effect.usedPacks = outcome.Skill, outcome.UsedPacks
		return outcome.Result, nil
	},
}

var todoUpdater = controlTool{
	name: "update_todos", description: "Replace the current todo list.",
	meta:   policy.ToolMeta{ReadOnly: true, Idempotent: true, Risk: policy.Low},
	schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["items"],"properties":{"items":{"type":"array","description":"Complete replacement list of todos.","maxItems":32,"items":{"type":"object","additionalProperties":false,"required":["task","status"],"properties":{"task":{"type":"string","minLength":1,"description":"Work item to complete."},"status":{"type":"string","description":"Current progress of the work item.","enum":["pending","in_progress","done"]}}}}}}`),
	execute: func(ctx context.Context, caller *toolContext, raw json.RawMessage) (policy.ToolResult, error) {
		var args struct {
			Items []TodoItem `json:"items"`
		}
		if err := decodeControl(raw, &args); err != nil || args.Items == nil || len(args.Items) > 32 {
			return policy.ToolResult{}, invalidControl("Provide an items array with at most 32 todos.")
		}
		for _, item := range args.Items {
			if strings.TrimSpace(item.Task) == "" || !slices.Contains([]string{"pending", "in_progress", "done"}, item.Status) {
				return policy.ToolResult{}, invalidControl("Each todo needs a task and a valid status.")
			}
		}
		if run := caller.run; run.handle != nil {
			data, err := json.Marshal(args.Items)
			if err != nil {
				return policy.ToolResult{}, err
			}
			if err := run.engine.store.SetSessionTodos(ctx, run.scope.SessionID, string(data)); err != nil {
				return policy.ToolResult{}, err
			}
		}
		caller.effect.todos, caller.effect.plan = args.Items, true
		return policy.ToolResult{Text: "Updated the run's todos."}, nil
	},
}

func newDelegateTool() controlTool {
	return controlTool{
		name: "delegate", description: "Run a sub-agent for a bounded task using parent-authorized tools.",
		meta:   policy.ToolMeta{Risk: policy.Medium, Timeout: 300 * time.Second},
		schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["task"],"properties":{"task":{"type":"string","minLength":1,"description":"Work item to complete."},"allowed_packs":{"type":"array","description":"Optional subset of parent tool packs available to the child.","items":{"type":"string"}},"timeout_seconds":{"type":"integer","description":"Maximum time for the child, in seconds.","minimum":1,"maximum":300},"max_iterations":{"type":"integer","description":"Maximum model steps for the child.","minimum":1,"maximum":20}}}`),
		execute: func(ctx context.Context, caller *toolContext, raw json.RawMessage) (policy.ToolResult, error) {
			var args struct {
				Task          string   `json:"task"`
				AllowedPacks  []string `json:"allowed_packs"`
				Timeout       *int     `json:"timeout_seconds"`
				MaxIterations *int     `json:"max_iterations"`
			}
			if err := decodeControl(raw, &args); err != nil || strings.TrimSpace(args.Task) == "" ||
				!validOptionalLimit(args.Timeout, 300) || !validOptionalLimit(args.MaxIterations, 20) {
				return policy.ToolResult{}, invalidControl("Provide a task and valid delegation limits.")
			}
			var allowed []string
			if args.AllowedPacks != nil {
				allowed = []string{}
				for name, entry := range caller.active {
					if slices.Contains(args.AllowedPacks, entry.pack) {
						allowed = append(allowed, name)
					}
				}
			}
			request := SubAgentRequest{Task: args.Task, AllowedTools: allowed}
			if args.Timeout != nil {
				request.Timeout = time.Duration(*args.Timeout) * time.Second
			}
			if args.MaxIterations != nil {
				request.MaxIterations = *args.MaxIterations
			}
			text, err := caller.run.engine.RunSubAgent(ctx, request)
			if errors.Is(err, ErrDelegateDepth) {
				caller.effect.category = "limit_exceeded"
			}
			return policy.ToolResult{Text: text}, err
		},
	}
}

func decodeControl(raw json.RawMessage, destination any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(destination)
}

func invalidControl(message string) error {
	return &policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: message}
}

func validOptionalLimit(value *int, limit int) bool {
	return value == nil || (*value >= 1 && *value <= limit)
}

func (e *Engine) availablePacks(context.Context) []string {
	names := slices.Sorted(maps.Keys(e.packs.always))
	for _, entry := range e.packs.BuildPackIndex() {
		switch entry.Kind {
		case "skill":
			names = append(names, entry.Name, "skill:"+entry.Name)
		case "workflow":
			names = append(names, entry.Name, "workflow:"+entry.Name)
		default:
			names = append(names, entry.Name)
		}
	}
	return names
}
