package cron

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"ageage/internal/policy"
	"ageage/internal/store"
)

// Scope carries trusted caller identity supplied by the host.
type Scope struct {
	RoomID, ThreadID, OwnerID, SessionID string
	Admin                                bool
}

type scopeKey struct{}

func WithScope(ctx context.Context, scope Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope)
}

type cronTool struct {
	scheduler   *Scheduler
	meta        policy.ToolMeta
	description string
	schema      json.RawMessage
}

var _ policy.Tool = cronTool{}

type manageTool struct{ cronTool }

var _ policy.ActionClassifier = manageTool{}

func (s *Scheduler) Tools() []policy.Tool {
	return []policy.Tool{
		cronTool{s, policy.ToolMeta{Name: "cron_list", Risk: policy.Low, ReadOnly: true, Idempotent: true}, "List scheduled jobs visible to the current caller.", json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"include_paused":{"type":"boolean","default":true}}}`)},
		cronTool{s, policy.ToolMeta{Name: "cron_upsert", Risk: policy.Medium, Idempotent: true}, "Create or update a scheduled job.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"id":{"type":"string"},"name":{"type":"string","minLength":1},"schedule":{"type":"string"},"cron":{"type":"string"},"at":{"type":"string"},"after":{"type":"string"},"timezone":{"type":"string","default":"UTC"},"target_type":{"type":"string","enum":["task","workflow"]},"target":{"type":"string","minLength":1},"task":{"type":"string"},"workflow":{"type":"string"},"args":{"type":"object"},"enabled":{"type":"boolean","default":true}},"allOf":[{"oneOf":[{"required":["schedule"]},{"required":["cron"]},{"required":["at"]},{"required":["after"]}]},{"oneOf":[{"required":["target_type","target"]},{"required":["task"]},{"required":["workflow"]}]}]}`)},
		manageTool{cronTool{s, policy.ToolMeta{Name: "cron_manage", Risk: policy.Medium}, "Pause, resume, remove, or run a scheduled job.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["id","action"],"properties":{"id":{"type":"string","minLength":1},"action":{"type":"string","enum":["pause","resume","remove","run"]}}}`)}},
	}
}

func (t cronTool) Name() string          { return t.meta.Name }
func (t cronTool) Meta() policy.ToolMeta { return t.meta }
func (t cronTool) Description() string   { return t.description }
func (t cronTool) Parameters() any       { return t.schema }

type manageArgs struct{ ID, Action string }

func (t manageTool) ClassifyAction(raw json.RawMessage) (policy.ActionInfo, error) {
	args, err := parseManage(raw)
	if err != nil {
		return policy.ActionInfo{}, err
	}
	meta := t.Meta()
	meta.Idempotent = args.Action != "run"
	return policy.ActionInfo{Meta: meta, ActionKey: t.Name() + "/" + args.Action, ActionLabel: args.Action, CanonicalScope: args.ID}, nil
}

func parseManage(raw json.RawMessage) (manageArgs, error) {
	var args manageArgs
	if err := decode(raw, &args); err != nil {
		return args, err
	}
	if strings.TrimSpace(args.ID) == "" {
		return args, invalid("A job ID is required.")
	}
	switch args.Action {
	case "pause", "resume", "remove", "run":
		return args, nil
	default:
		return args, invalid("Action must be pause, resume, remove, or run.")
	}
}

func (t cronTool) Execute(ctx context.Context, raw json.RawMessage) (policy.ToolResult, error) {
	if InCronContext(ctx) {
		return policy.ToolResult{}, cronDenied()
	}
	scope, ok := ctx.Value(scopeKey{}).(Scope)
	if !ok || (!scope.Admin && (scope.OwnerID == "" || scope.RoomID == "")) {
		return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "A trusted caller scope is required."}
	}
	s := t.scheduler
	switch t.Name() {
	case "cron_list":
		var args struct {
			IncludePaused *bool `json:"include_paused"`
		}
		if err := decode(raw, &args); err != nil {
			return policy.ToolResult{}, err
		}
		jobs, err := s.Store.ListJobs(ctx)
		if err != nil {
			return policy.ToolResult{}, err
		}
		visible := make([]store.Job, 0)
		for _, job := range jobs {
			if scope.canAccess(job) && (job.Enabled || args.IncludePaused == nil || *args.IncludePaused) {
				visible = append(visible, job)
			}
		}
		return result(visible)
	case "cron_upsert":
		s.mu.Lock()
		defer s.mu.Unlock()
		var args UpsertRequest
		if err := decode(raw, &args); err != nil {
			return policy.ToolResult{}, err
		}
		job, _, err := s.upsert(ctx, scope, args)
		if err != nil {
			return policy.ToolResult{}, err
		}
		return result(job)
	default:
		args, err := parseManage(raw)
		if err != nil {
			return policy.ToolResult{}, err
		}
		s.mu.Lock()
		job, err := s.visibleJob(ctx, scope, args.ID)
		if err != nil {
			s.mu.Unlock()
			return policy.ToolResult{}, err
		}
		if args.Action == "run" {
			output, err := s.runNowLocked(ctx, job)
			return policy.ToolResult{Text: output}, err
		}
		defer s.mu.Unlock()
		updated, err := s.manage(ctx, job, args.Action)
		if err != nil {
			return policy.ToolResult{}, err
		}
		return result(updated)
	}
}

func (s *Scheduler) Manage(ctx context.Context, id, action string) (store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.visibleJob(ctx, Scope{Admin: true}, id)
	if err != nil {
		return store.Job{}, err
	}
	return s.manage(ctx, job, action)
}

func (s *Scheduler) manage(ctx context.Context, job store.Job, action string) (store.Job, error) {
	var err error

	if action == "remove" {
		if s.running[job.ID] {
			return store.Job{}, policy.ErrorEnvelope{Category: policy.Conflict, Message: "The job is already running."}
		}
		err = s.Store.DeleteJob(ctx, job.ID)
	} else {
		job.Enabled = action == "resume"
		if job.Enabled {
			now := time.Now()
			if job.ScheduleKind == "once" && job.NextRunAt <= now.UnixMilli() {
				return store.Job{}, invalid("An expired one-shot job needs a new schedule.")
			}
			if job.ScheduleKind == "cron" {
				schedule, parseErr := ParseSchedule(job.ScheduleExpr, job.Timezone, now)
				if parseErr != nil {
					return store.Job{}, invalid(parseErr.Error())
				}
				job.NextRunAt = schedule.Next(now).UnixMilli()
			}
		}
		err = s.Store.UpdateJob(ctx, job)
	}
	if err != nil {
		return store.Job{}, err
	}
	s.Notify()
	if action == "remove" {
		return job, nil
	}
	updated, _, err := s.Store.GetJob(ctx, job.ID)
	return updated, err
}

type UpsertRequest struct {
	ID, Name, Schedule, Cron, At, After, Timezone, Target, Task, Workflow string
	TargetType                                                            string `json:"target_type"`
	Args                                                                  map[string]any
	Enabled                                                               *bool
}

type TargetPayload struct {
	Target string         `json:"target"`
	Args   map[string]any `json:"args,omitempty"`
}

func (s *Scheduler) Upsert(ctx context.Context, scope Scope, args UpsertRequest) (store.Job, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upsert(ctx, scope, args)
}

func (s *Scheduler) upsert(ctx context.Context, scope Scope, args UpsertRequest) (store.Job, bool, error) {
	args.Name = strings.TrimSpace(args.Name)
	if args.Name == "" {
		return store.Job{}, false, invalid("A job name is required.")
	}
	if args.TargetType != "" || args.Target != "" {
		if args.Task != "" || args.Workflow != "" {
			return store.Job{}, false, invalid("Specify one job target.")
		}
	} else if args.Task != "" && args.Workflow == "" {
		args.TargetType, args.Target = "task", args.Task
	} else if args.Workflow != "" && args.Task == "" {
		args.TargetType, args.Target = "workflow", args.Workflow
	}
	if (args.TargetType != "task" && args.TargetType != "workflow") || strings.TrimSpace(args.Target) == "" {
		return store.Job{}, false, invalid("Specify one task or workflow target.")
	}
	schedules := 0
	for _, value := range []string{args.Schedule, args.Cron, args.At, args.After} {
		if value != "" {
			schedules++
		}
	}
	if schedules != 1 {
		return store.Job{}, false, invalid("Specify one schedule, cron, at, or after value.")
	}
	job := store.Job{RoomID: scope.RoomID, ThreadID: scope.ThreadID, OwnerID: scope.OwnerID, Enabled: true}
	var err error
	if args.ID != "" {
		job, err = s.visibleJob(ctx, scope, args.ID)
		if err != nil {
			return store.Job{}, false, err
		}
	}
	targetRoom, targetOwner := job.RoomID, job.OwnerID
	if scope.Admin && scope.RoomID != "" {
		targetRoom = scope.RoomID
	}
	if scope.Admin && scope.OwnerID != "" {
		targetOwner = scope.OwnerID
	}
	jobs, err := s.Store.ListJobs(ctx)
	if err != nil {
		return store.Job{}, false, err
	}
	for _, existing := range jobs {
		if existing.RoomID == targetRoom && existing.ThreadID == job.ThreadID && existing.OwnerID == targetOwner && existing.Name == args.Name {
			if args.ID != "" && args.ID != existing.ID {
				return store.Job{}, false, policy.ErrorEnvelope{Category: policy.Conflict, Message: "Another job already has this name."}
			}
			if args.ID == "" {
				job = existing
			}
			break
		}
	}
	now := time.Now()
	zone := args.Timezone
	if zone == "" {
		zone = "UTC"
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return store.Job{}, false, invalid(err.Error())
	}
	expression := args.Schedule
	if expression == "" {
		expression = args.Cron
	}
	if expression != "" {
		schedule, err := ParseSchedule(expression, zone, now)
		if err != nil {
			return store.Job{}, false, invalid(err.Error())
		}
		if job.ScheduleKind != "cron" || job.ScheduleExpr != expression || job.Timezone != zone {
			job.NextRunAt = schedule.Next(now).UnixMilli()
		}
		job.ScheduleKind, job.ScheduleExpr = "cron", expression
	} else {
		expression := args.At
		if expression == "" {
			expression = args.After
		}
		if job.ScheduleKind != "once" || job.ScheduleExpr != expression {
			next, err := onceTime(args.At, args.After, now)
			if err != nil {
				return store.Job{}, false, invalid(err.Error())
			}
			job.NextRunAt = next.UnixMilli()
		}
		job.ScheduleKind, job.ScheduleExpr = "once", expression
	}
	payload, err := json.Marshal(TargetPayload{args.Target, args.Args})
	if err != nil {
		return store.Job{}, false, err
	}
	job.Name, job.Timezone, job.TargetKind, job.TargetPayload = args.Name, zone, args.TargetType, string(payload)
	if args.Enabled != nil {
		job.Enabled = *args.Enabled
	}
	if job.ScheduleKind == "once" && job.NextRunAt == 0 {
		job.Enabled = false
	}
	created := job.ID == ""
	if created {
		if scope.RoomID == "" || scope.OwnerID == "" {
			return store.Job{}, false, invalid("A room and owner are required to create a job.")
		}
		job, err = s.Store.CreateJob(ctx, job)
	} else {
		if scope.Admin && scope.RoomID != "" {
			job.RoomID, job.ThreadID = scope.RoomID, scope.ThreadID
		}
		if scope.Admin && scope.OwnerID != "" {
			job.OwnerID = scope.OwnerID
		}
		err = s.Store.UpdateJob(ctx, job)
		if err == nil {
			job, _, err = s.Store.GetJob(ctx, job.ID)
		}
	}
	if err != nil {
		return store.Job{}, false, err
	}
	s.Notify()
	return job, created, nil
}

func (scope Scope) canAccess(job store.Job) bool {
	return scope.Admin || (scope.RoomID == job.RoomID && scope.OwnerID == job.OwnerID)
}

func (s *Scheduler) visibleJob(ctx context.Context, scope Scope, id string) (store.Job, error) {
	job, found, err := s.Store.GetJob(ctx, id)
	if err == nil && (!found || !scope.canAccess(job)) {
		err = policy.ErrorEnvelope{Category: policy.NotFound, Message: "Job not found."}
	}
	return job, err
}

func decode(raw json.RawMessage, dest any) error {
	if !json.Valid(raw) || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return invalid("Expected a JSON object.")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return invalid(err.Error())
	}
	return nil
}

func result(value any) (policy.ToolResult, error) {
	encoded, err := json.Marshal(value)
	return policy.ToolResult{Text: string(encoded)}, err
}

func invalid(message string) error {
	return policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: message}
}
func cronDenied() error {
	return policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "Cron tools are unavailable during cron runs."}
}
