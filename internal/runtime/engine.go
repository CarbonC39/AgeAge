package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"ageage/internal/config"
	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/store"
	"ageage/internal/tools"

	"github.com/google/uuid"
)

var (
	ErrSessionBusy   = errors.New("session already has an active run")
	ErrTruncated     = errors.New("model response reached its output limit")
	ErrRefusal       = errors.New("model refused the request")
	ErrEmptyResponse = errors.New("model returned no final text")
	ErrRunTokens     = errors.New("run token limit reached")
	ErrIterations    = errors.New("run iteration limit reached")
	ErrContextLimit  = errors.New("prompt exceeds the model context window")
	ErrDelegateDepth = errors.New("maximum delegation depth reached")
	ErrRepeatedTool  = errors.New("tool call repeatedly failed")
)

// EmptyResponseError identifies the step that could not produce a final response.
type EmptyResponseError struct {
	Stage        string
	Iteration    int
	FinishReason string
	LastRole     string
}

func (e *EmptyResponseError) Error() string {
	detail := fmt.Sprintf("model step %s (iteration %d)", e.Stage, e.Iteration)
	if e.LastRole != "" {
		detail += fmt.Sprintf(", last role %q", e.LastRole)
	}
	if e.FinishReason != "" {
		detail += fmt.Sprintf(", finish reason %q", e.FinishReason)
	}
	return detail
}

func (e *EmptyResponseError) Unwrap() error { return ErrEmptyResponse }

type LLMClient interface {
	Complete(context.Context, llm.ChatRequest) (*llm.Response, error)
}

type EngineOptions struct {
	Store         *store.Store
	Client        LLMClient
	SummaryClient LLMClient
	Config        config.Config
	Policy        policy.Config
	Packs         *PackCatalog
	Prompt        PromptSnapshot
	Snapshot      func(context.Context, string) (PromptSnapshot, error)
	MemoryPath    string
	RecentTurns   int
	MaxParallel   int
	Usage         *llm.UsageTracker
}

type Engine struct {
	runs          runRegistry
	delegateTool  controlTool
	dispatcher    *policy.ToolDispatcher
	store         *store.Store
	client        LLMClient
	summaryClient LLMClient
	packs         *PackCatalog
	prompt        PromptSnapshot
	snapshot      func(context.Context, string) (PromptSnapshot, error)
	memoryPath    string
	memoryBytes   int
	model         string
	provider      llm.Provider
	summaryModel  string
	temperature   float64
	contextWindow int
	outputTokens  int
	recentTurns   int
	maxParallel   int
	maxIterations int
	maxTokens     int
	timeout       time.Duration
	maxDepth      int
	multimodal    config.MultimodalConfig
	usage         *llm.UsageTracker
}

func NewEngine(opts EngineOptions) (*Engine, error) {
	if opts.Store == nil || opts.Client == nil {
		return nil, errors.New("runtime requires a store and model client")
	}
	cfg := opts.Config
	if opts.Packs == nil {
		opts.Packs = NewPackCatalog(PackCatalogOptions{Store: opts.Store, MaxOpenPacks: cfg.Tools.MaxOpenPacks})
	}
	if opts.Packs.store != opts.Store {
		return nil, errors.New("runtime and pack catalog must share a store")
	}
	if opts.Policy.PolicyVersion == "" {
		opts.Policy.PolicyVersion = "runtime"
	}
	if opts.Policy.ParseArgs == nil {
		opts.Policy.ParseArgs = llm.ParseArgs
	}
	if opts.Policy.RO == nil {
		opts.Policy.RO = slices.Clone(cfg.Sandbox.RO)
	}
	if opts.Policy.RW == nil {
		opts.Policy.RW = slices.Clone(cfg.Sandbox.RW)
	}
	if opts.Policy.Rules == nil {
		for _, rule := range cfg.Permissions {
			opts.Policy.Rules = append(opts.Policy.Rules, policy.Rule{
				Tool: rule.Match.Tool, Risk: rule.Match.Risk, Path: rule.Match.Path,
				Command: rule.Match.Command, ReadOnly: rule.Match.ReadOnly, Action: policy.Action(rule.Action),
			})
		}
	}
	if send := opts.Policy.SendApproval; send != nil {
		opts.Policy.SendApproval = func(ctx context.Context, request policy.ApprovalRequest) (string, error) {
			if caller, _ := ctx.Value(toolContextKey{}).(*toolContext); caller != nil {
				caller.run.emit(caller.run.progress.OnWaiting, ProgressEvent{Label: request.Tool, Status: "approval"})
			}
			return send(ctx, request)
		}
	}
	dispatcher, err := policy.NewToolDispatcher(opts.Policy)
	if err != nil {
		return nil, err
	}
	opts.Prompt.MemoryPreload = opts.Prompt.MemoryPreload || cfg.Memory.Preload
	if opts.Prompt.RWRoots == nil {
		opts.Prompt.RWRoots = slices.Clone(cfg.Sandbox.RW)
	}
	if opts.Prompt.RORoots == nil {
		opts.Prompt.RORoots = slices.Clone(cfg.Sandbox.RO)
	}
	if opts.Prompt.SandboxSummary == "" && cfg.Sandbox.Backend != "" {
		opts.Prompt.SandboxSummary = cfg.Sandbox.Backend + " (network=" + cfg.Sandbox.Network + ")"
	}
	window := positiveOr(cfg.LLM.ContextWindow, 131072)
	if opts.Usage == nil {
		opts.Usage = &llm.UsageTracker{}
	}
	e := &Engine{dispatcher: dispatcher, delegateTool: newDelegateTool(), usage: opts.Usage,
		store: opts.Store, client: opts.Client, summaryClient: opts.SummaryClient,
		packs: opts.Packs, prompt: opts.Prompt, snapshot: opts.Snapshot,
		memoryPath: opts.MemoryPath, memoryBytes: min(6144, positiveOr(cfg.Memory.MaxBytes, 6144)),
		model: cfg.LLM.Model, summaryModel: cfg.LLM.SummaryModel, temperature: cfg.LLM.Temperature, provider: llm.Provider(cfg.LLM.Provider),
		contextWindow: window,
		outputTokens:  positiveOr(cfg.LLM.MaxTokens, min(4096, max(1, window/8))),
		recentTurns:   positiveOr(opts.RecentTurns, defaultRecentTurns),
		maxParallel:   positiveOr(opts.MaxParallel, 4),
		maxIterations: positiveOr(cfg.Limits.MaxIterations, 32),
		maxTokens:     positiveOr(cfg.Limits.MaxRunTokens, 1_000_000),
		timeout:       time.Duration(positiveOr(cfg.Limits.RunTimeoutSec, 300)) * time.Second,
		maxDepth:      positiveOr(cfg.Limits.MaxDelegateDepth, 2), multimodal: cfg.Multimodal,
	}
	return e, nil
}

func positiveOr(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

type ProgressEvent struct {
	ID, Label, Detail, Status string
	Todos                     []TodoItem
	Restored                  bool // The todo list was loaded from the session.
	At                        time.Time
}

type ProgressCallbacks struct {
	OnPhase, OnToolStart, OnToolEnd, OnPlanUpdated, OnWaiting, OnDone func(ProgressEvent)
}

type TurnRequest struct {
	SessionID, EventID, Text string
	Context                  TurnContext
	Attachments              []store.StagedFile
	ApproverID               string
	RequesterID, Skill       string
	Retry                    bool
	MaxIterations            int
	// Nil inherits mounted tools. A non-nil list restricts them to its intersection, and an empty list allows none.
	AllowedTools            []string
	Unattended, Cron, Admin bool
	Progress                ProgressCallbacks
}

type TurnResult struct {
	TurnID     string
	Text       string
	Iterations int
	Tokens     int
	Truncated  bool
	Refusal    bool
	Usage      llm.Usage
}

func (e *Engine) RunTurn(ctx context.Context, req TurnRequest) (result TurnResult, err error) {
	if req.SessionID == "" {
		return result, errors.New("session ID is required")
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	handle, claimed := e.Claim(ctx, req.SessionID)
	if !claimed {
		return result, claimError(ctx)
	}
	defer handle.Close()
	ctx = handle.Context()

	session, err := e.session(ctx, req.SessionID)
	if err != nil {
		return result, err
	}
	isCron := req.Cron || policy.InScheduledRun(ctx)
	scope := policy.DispatchRequest{
		SessionID: req.SessionID, RoomID: session.RoomID, ThreadID: session.ThreadID,
		RunID: uuid.NewString(), ApproverID: req.ApproverID, AllowedTools: slices.Clone(req.AllowedTools),
		Unattended: req.Unattended || isCron, Cron: isCron,
	}
	run := e.newRun(scope, req.Progress)
	run.handle = handle
	run.admin = req.Admin
	run.requester = req.RequesterID
	defer run.releaseFiles()
	defer func() {
		event := ProgressEvent{Status: "done"}
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			event.Status = "cancelled"
		case err != nil:
			event.Status = "error"
			event.Detail = RunFailure(err).Message
		}
		run.emit(run.progress.OnDone, event)
		if len(run.todos) > 0 && !pendingTodos(run.todos) {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if clearErr := e.store.SetSessionTodos(cleanup, req.SessionID, "[]"); clearErr != nil {
				err = errors.Join(err, clearErr)
			}
		}
	}()
	if err := json.Unmarshal([]byte(session.TodosJSON), &run.todos); err != nil {
		run.todos = nil
		return result, fmt.Errorf("decode session todos: %w", err)
	}
	if len(run.todos) > 0 {
		run.emit(run.progress.OnPlanUpdated, ProgressEvent{Todos: slices.Clone(run.todos), Restored: true})
	}
	run.history, err = e.loadHistory(ctx, req.SessionID)
	if err != nil {
		return result, err
	}
	run.system = findSnapshot(run.history).msg.Content
	if run.system == "" {
		snapshot, captureErr := e.captureSnapshot(ctx, req.SessionID)
		if captureErr != nil {
			return result, captureErr
		}
		if err := run.append(ctx, snapshot); err != nil {
			return result, err
		}
		run.system = snapshot.msg.Content
	}
	if req.Retry {
		found := false
		for i := len(run.history) - 1; i >= 0; i-- {
			record := run.history[i]
			if record.row.Kind != "user_input" || record.row.TurnID == "" {
				continue
			}
			found = true
			if req.Text == "" {
				req.Text = record.RawInput
				if req.Text == "" {
					req.Text = record.msg.Content
				}
			}
			for _, ref := range record.row.Refs {
				file, staged, openErr := e.store.OpenStaged(ctx, req.SessionID, ref)
				if openErr != nil {
					return result, openErr
				}
				file.Close()
				run.pinFile(ref)
				req.Attachments = append(req.Attachments, staged)
			}
			turn := record.row.TurnID
			run.history = slices.DeleteFunc(run.history, func(r historyRecord) bool {
				return r.row.TurnID == turn || (record.Compacted && r.row.Kind == "summary")
			})
			if err := e.replaceHistory(ctx, req.SessionID, run.history); err != nil {
				return result, err
			}
			break
		}
		if !found {
			return result, store.ErrNotFound
		}
	}
	if req.Skill != "" {
		raw, _ := json.Marshal(map[string]string{"name": "skill:" + req.Skill})
		skillTool := tools.NewOpenPack(func(context.Context) []string { return []string{"skill:" + req.Skill} }, func(ctx context.Context, name string) (string, error) {
			outcome, err := e.packs.OpenPack(ctx, req.SessionID, name)
			return outcome.Result.Text, err
		})
		dispatcher, err := e.dispatcher.WithTools(skillTool)
		if err != nil {
			return result, err
		}
		skillScope := scope
		skillScope.Tool, skillScope.Args = "open_pack", string(raw)
		skill, err := dispatcher.Dispatch(ctx, skillScope)
		if err != nil {
			return result, err
		}
		req.Text = strings.TrimSpace(req.Text) + "\n\n<skill>\n" + skill.Text + "\n</skill>"
	}
	tc := req.Context
	if tc.StartedAt.IsZero() {
		tc.StartedAt = time.Now()
	}
	tc.RoomID, tc.ThreadID = session.RoomID, session.ThreadID
	envelope := BuildUserTurnEnvelope(inputText(req.Text, req.Attachments), tc, 0)
	if err := run.appendInput(ctx, "user_input", envelope, req.EventID, req.Attachments, req.Text); err != nil {
		return result, err
	}
	result, err = run.loop(ctx, min(e.maxIterations, positiveOr(req.MaxIterations, e.maxIterations)), nil)
	if err != nil && !result.Truncated && !result.Refusal {
		err = run.saveTerminal(ctx, result.Text, err)
	}
	return result, err
}

func inputText(text string, attachments []store.StagedFile) string {
	var b strings.Builder
	b.WriteString(text)
	for _, file := range attachments {
		fmt.Fprintf(&b, "\n[Attachment %q; ref: %s%s]", sanitizeInline(file.Filename), attachmentPrefix, file.Ref)
	}
	return b.String()
}

func (e *Engine) session(ctx context.Context, id string) (store.Session, error) {
	session, found, err := e.store.FindSession(ctx, id)
	if err == nil && !found {
		err = store.ErrNotFound
	}
	return session, err
}

func claimError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrSessionBusy
}

func (e *Engine) PrepareSteering(sessionID string, fn func(context.Context) SteeringInput) bool {
	e.runs.Lock()
	handle := e.runs.bySession[sessionID]
	e.runs.Unlock()
	return handle != nil && handle.Prepare(fn)
}

func (e *Engine) Stop(sessionID string) bool { return e.runs.stop(sessionID) }
func (e *Engine) ActiveCount() int           { return e.runs.count() }

func (e *Engine) UsageStats() (cacheHitRatio float64, cacheReported bool, lastPromptTokens int) {
	cacheHitRatio, cacheReported = e.usage.CacheHitRatio()
	return cacheHitRatio, cacheReported, e.usage.LastPromptTokens()
}

func (e *Engine) captureSnapshot(ctx context.Context, sessionID string) (historyRecord, error) {
	snapshot := e.prompt
	if e.snapshot != nil {
		var err error
		snapshot, err = e.snapshot(ctx, sessionID)
		if err != nil {
			return historyRecord{}, err
		}
	}
	if e.memoryPath != "" && snapshot.MemoryPreload {
		file, err := os.Open(e.memoryPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			snapshot.MemoryMD = ""
		case err != nil:
			return historyRecord{}, fmt.Errorf("open memory snapshot: %w", err)
		default:
			memory, readErr := io.ReadAll(io.LimitReader(file, int64(e.memoryBytes)+1))
			closeErr := file.Close()
			if err := errors.Join(readErr, closeErr); err != nil {
				return historyRecord{}, fmt.Errorf("read memory snapshot: %w", err)
			}
			snapshot.MemoryMD = truncateUTF8(string(memory), e.memoryBytes)
		}
	}
	snapshot.AlwaysPacks = sortedUniqueCopy(append(slices.Clone(snapshot.AlwaysPacks), slices.Sorted(maps.Keys(e.packs.always))...))
	if index := e.packs.BuildPackIndex(); len(index) > 0 {
		snapshot.Packs = index
	}
	return historyRecord{
		row:        store.Message{Kind: "resource"},
		msg:        llm.Message{Role: "system", Content: BuildStaticSystemPrompt(snapshot)},
		recordMeta: recordMeta{MemoryPreload: snapshot.MemoryPreload},
	}, nil
}

func findSnapshot(history []historyRecord) historyRecord {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].isSnapshot() {
			return history[i]
		}
	}
	return historyRecord{}
}

func (e *Engine) loadHistory(ctx context.Context, sessionID string) ([]historyRecord, error) {
	rows, err := e.store.ListMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return readHistory(rows)
}

func (e *Engine) replaceHistory(ctx context.Context, sessionID string, history []historyRecord) error {
	rows := make([]store.Message, 0, len(history))
	for _, record := range history {
		row, err := record.encode()
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	return e.store.ReplaceMessagesForCompaction(ctx, sessionID, rows)
}

func (e *Engine) SummarizeNow(ctx context.Context, sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("session ID is required")
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	handle, claimed := e.Claim(ctx, sessionID)
	if !claimed {
		return "", claimError(ctx)
	}
	defer handle.Close()
	handle.TryFinish()
	ctx = handle.Context()
	if _, err := e.session(ctx, sessionID); err != nil {
		return "", err
	}
	history, err := e.loadHistory(ctx, sessionID)
	if err != nil {
		return "", err
	}
	_, summary, changed, err := e.compact(ctx, sessionID, history, 0, "", true, &runBudget{})
	if !changed && err == nil {
		summary = "There is no new history to summarize."
	}
	return summary, err
}

func (e *Engine) UndoLastTurn(ctx context.Context, sessionID string) (int, error) {
	if sessionID == "" {
		return 0, errors.New("session ID is required")
	}
	handle, claimed := e.Claim(ctx, sessionID)
	if !claimed {
		return 0, claimError(ctx)
	}
	defer handle.Close()
	handle.TryFinish()
	ctx = handle.Context()
	if _, err := e.session(ctx, sessionID); err != nil {
		return 0, err
	}
	history, err := e.loadHistory(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	for i := len(history) - 1; i >= 0; i-- {
		record := history[i]
		if record.row.Kind != "user_input" || record.row.TurnID == "" {
			continue
		}
		turn := record.row.TurnID
		count := 0
		for _, item := range history {
			if item.row.TurnID == turn {
				count++
			}
		}
		keep := slices.DeleteFunc(history, func(r historyRecord) bool {
			return r.row.TurnID == turn || (record.Compacted && r.row.Kind == "summary")
		})
		if err := e.replaceHistory(ctx, sessionID, keep); err != nil {
			return 0, err
		}
		return count, nil
	}
	return 0, nil
}

// WorkflowToolIsIdempotent checks the concrete action on the tool mounted for this caller.
func (e *Engine) WorkflowToolIsIdempotent(ctx context.Context, scope policy.DispatchRequest, name string, raw json.RawMessage) bool {
	tool, scope, err := e.workflowTool(ctx, scope, name)
	if err != nil {
		return false
	}
	if (scope.AllowedTools != nil && !slices.Contains(scope.AllowedTools, name)) ||
		(scope.ParentTools != nil && !slices.Contains(scope.ParentTools, name)) ||
		(scope.Cron && strings.HasPrefix(name, "cron_")) {
		return false
	}
	return isReadOnlyIdempotent(tool, raw)
}

// DispatchWorkflowTool applies the workflow caller's session and parent capabilities.
func (e *Engine) DispatchWorkflowTool(ctx context.Context, scope policy.DispatchRequest, name, raw string) (policy.ToolResult, error) {
	tool, scope, err := e.workflowTool(ctx, scope, name)
	if err != nil {
		return policy.ToolResult{}, err
	}
	dispatcher, err := e.dispatcher.WithTools(tool)
	if err != nil {
		return policy.ToolResult{}, err
	}
	scope.Tool, scope.Args = name, raw
	return dispatcher.Dispatch(ctx, scope)
}

func (e *Engine) workflowTool(ctx context.Context, scope policy.DispatchRequest, name string) (policy.Tool, policy.DispatchRequest, error) {
	if name == "workflow_run" {
		return nil, scope, &policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "Nested workflow runs are unavailable."}
	}
	caller, _ := ctx.Value(toolContextKey{}).(*toolContext)
	if caller != nil {
		scope = caller.run.scope
		scope.AllowedTools = slices.Sorted(maps.Keys(caller.active))
		tool := caller.active[name].tool
		if tool == nil {
			return nil, scope, &policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "Tool is unavailable to the workflow caller."}
		}
		if name == "open_pack" || name == "delegate" || name == "update_todos" {
			return nil, scope, &policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "This runtime control is unavailable inside a workflow."}
		}
		return tool, scope, nil
	}

	session, err := e.session(ctx, scope.SessionID)
	if err != nil {
		return nil, scope, err
	}
	active, err := e.sessionTools(ctx, session)
	if err != nil {
		return nil, scope, err
	}
	tool := active[name].tool
	if tool == nil || name == "delegate" || name == "update_todos" {
		return nil, scope, &policy.ErrorEnvelope{Category: policy.NotFound, Message: "Tool is unavailable in this workflow session."}
	}
	if name == "open_pack" {
		tool = tools.NewOpenPack(e.availablePacks, func(ctx context.Context, name string) (string, error) {
			outcome, err := e.packs.OpenPack(ctx, scope.SessionID, name)
			return outcome.Result.Text, err
		})
	}
	return tool, scope, nil
}
