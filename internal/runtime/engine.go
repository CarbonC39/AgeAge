package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"ageage/internal/config"
	"ageage/internal/cron"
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
	store         *store.Store
	client        LLMClient
	summaryClient LLMClient
	packs         *PackCatalog
	policy        policy.Config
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
	opts.Policy.DenyNetwork = opts.Policy.DenyNetwork || cfg.Sandbox.Network == "deny"
	if opts.Policy.Rules == nil {
		for _, rule := range cfg.Permissions {
			opts.Policy.Rules = append(opts.Policy.Rules, policy.Rule{
				Tool: rule.Match.Tool, Risk: rule.Match.Risk, Path: rule.Match.Path,
				Command: rule.Match.Command, ReadOnly: rule.Match.ReadOnly, Action: policy.Action(rule.Action),
			})
		}
	}
	if _, err := policy.NewToolDispatcher(opts.Policy); err != nil {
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
	e := &Engine{usage: opts.Usage,
		store: opts.Store, client: opts.Client, summaryClient: opts.SummaryClient,
		packs: opts.Packs, policy: opts.Policy, prompt: opts.Prompt, snapshot: opts.Snapshot,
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
	Label, Detail, Status string
	Todos                 []TodoItem
	At                    time.Time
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
	AllowedTools             []string
	Unattended, Cron, Admin  bool
	Progress                 ProgressCallbacks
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

type SubAgentRequest struct {
	SessionID, Task, TaskContext string
	ParentTools, AllowedTools    []string
	Depth, MaxIterations         int
	Timeout                      time.Duration
	ApproverID                   string
	Unattended, Cron             bool
	Progress                     ProgressCallbacks
}

type runBudget struct {
	tokens, iterations int
	usage              llm.UsageTracker
}

type runState struct {
	engine    *Engine
	handle    *RunHandle
	turnID    string
	scope     policy.DispatchRequest
	admin     bool
	requester string
	depth     int

	history []historyRecord
	system  string
	todos   []TodoItem
	vision  *visionGuard
	budget  *runBudget

	progress           ProgressCallbacks
	progressMu         sync.Mutex
	activeSkills       map[string]bool
	failures           map[string]int
	pinned             []string
	lastPromptEstimate int
	lastPromptActual   int
}

func (s *runState) emit(callback func(ProgressEvent), event ProgressEvent) {
	if callback != nil {
		s.progressMu.Lock()
		defer s.progressMu.Unlock()
		event.At = time.Now()
		callback(event)
	}
}

func (e *Engine) newRun(scope policy.DispatchRequest, progress ProgressCallbacks) *runState {
	return &runState{
		engine: e, scope: scope, turnID: scope.RunID, progress: progress,
		budget: &runBudget{}, activeSkills: make(map[string]bool), failures: make(map[string]int),
		vision: newVisionGuard(e.multimodal.Vision, e.multimodal.MaxAttachmentBytes, e.multimodal.MaxTurnAttachmentBytes),
	}
}

func (e *Engine) RunTurn(ctx context.Context, req TurnRequest) (result TurnResult, err error) {
	if req.SessionID == "" {
		return result, errors.New("session ID is required")
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	handle, claimed := Claim(ctx, req.SessionID)
	if !claimed {
		return result, claimError(ctx)
	}
	defer handle.Close()
	ctx = handle.Context()

	session, err := e.session(ctx, req.SessionID)
	if err != nil {
		return result, err
	}
	isCron := req.Cron || cron.InCronContext(ctx)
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
		event := ProgressEvent{Label: "Run finished", Status: "done"}
		if err != nil {
			event.Status = "error"
			event.Detail = truncateUTF8(err.Error(), 240)
		}
		run.emit(run.progress.OnDone, event)
	}()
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
		cfg := e.policy
		skillTool := tools.NewOpenPack(func(context.Context) []string { return []string{"skill:" + req.Skill} }, func(ctx context.Context, name string) (string, error) {
			outcome, err := e.packs.OpenPack(ctx, req.SessionID, name)
			return outcome.Result.Text, err
		})
		dispatcher, err := policy.NewToolDispatcher(cfg, skillTool)
		if err != nil {
			return result, err
		}
		skillScope := scope
		skillScope.Tool, skillScope.Args = "open_pack", string(raw)
		skill, err := cron.Dispatch(ctx, dispatcher, skillScope)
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
	activeRuns.Lock()
	handle := activeRuns.bySession[sessionID]
	activeRuns.Unlock()
	return handle != nil && handle.Prepare(fn)
}

func (e *Engine) Stop(sessionID string) bool { return Stop(sessionID) }
func (e *Engine) ActiveCount() int           { return ActiveCount() }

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

func (s *runState) append(ctx context.Context, record historyRecord) error {
	return s.appendGroup(ctx, []historyRecord{record})
}

func (s *runState) appendGroup(ctx context.Context, records []historyRecord) error {
	if s.handle != nil {
		rows := make([]store.Message, 0, len(records))
		for _, record := range records {
			record.row.SessionID = s.scope.SessionID
			row, err := record.encode()
			if err != nil {
				return err
			}
			rows = append(rows, row)
		}
		// The store exposes individual appends. Finish a dispatched group even
		// if cancellation arrived, and bound the time spent saving it.
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for i, row := range rows {
			stored, err := s.engine.store.AppendMessage(saveCtx, row)
			if err != nil {
				return err
			}
			records[i].row = stored
		}
	}
	s.history = append(s.history, records...)
	return nil
}

func (s *runState) appendInput(ctx context.Context, kind, text, eventID string, attachments []store.StagedFile, rawInput ...string) error {
	var meta recordMeta
	if len(rawInput) > 0 {
		meta.RawInput = rawInput[0]
	}
	var refs []string
	for _, file := range attachments {
		refs = append(refs, file.Ref)
	}
	return s.append(ctx, historyRecord{
		recordMeta: meta,
		row:        store.Message{TurnID: s.turnID, Kind: kind, EventID: eventID, Refs: sortedUniqueCopy(refs)},
		msg:        llm.Message{Role: "user", Content: text},
	})
}

func (s *runState) drain(ctx context.Context) (int, error) {
	if s.handle == nil {
		return 0, nil
	}
	if s.handle.preparing() {
		s.emit(s.progress.OnWaiting, ProgressEvent{Label: "Waiting for follow-up input"})
	}
	inputs := s.handle.Drain(ctx)
	for _, input := range inputs {
		if err := s.appendInput(ctx, "steering", inputText(input.Text, input.Attachments), input.EventID, input.Attachments); err != nil {
			return 0, err
		}
	}
	return len(inputs), ctx.Err()
}

func (e *Engine) complete(ctx context.Context, client LLMClient, req llm.ChatRequest, budget *runBudget, main bool) (*llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	estimated := llm.EstimateTokens(req.Messages, req.Tools)
	remaining := e.maxTokens - budget.tokens - estimated
	if remaining <= 0 {
		return nil, ErrRunTokens
	}
	req.MaxTokens = min(req.MaxTokens, remaining)
	response, err := client.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, ErrEmptyResponse
	}
	usage := response.Usage
	if usage.PromptTokens <= 0 {
		usage.PromptTokens = estimated
	}
	if usage.CompletionTokens <= 0 {
		usage.CompletionTokens = messageTokens(response.Message)
	}
	usage.TotalTokens = max(usage.TotalTokens, usage.PromptTokens+usage.CompletionTokens)
	budget.tokens += usage.TotalTokens
	budget.usage.Add(usage)
	if main {
		e.usage.Add(usage)
	}
	if budget.tokens > e.maxTokens {
		return response, ErrRunTokens
	}
	return response, ctx.Err()
}

func (s *runState) loop(ctx context.Context, iterationLimit int, fixed map[string]mountedTool) (result TurnResult, err error) {
	e := s.engine
	result.TurnID = s.turnID
	startTokens := s.budget.tokens
	defer func() { result.Tokens = s.budget.tokens - startTokens; result.Usage = s.budget.usage.Snapshot() }()
	nudges := 0

	for result.Iterations < iterationLimit && s.budget.iterations < e.maxIterations {
		if _, err := s.drain(ctx); err != nil {
			return result, err
		}
		active, tail, err := s.stepInputs(ctx, fixed)
		if err != nil {
			return result, err
		}
		defs, names := toolDefinitions(active)
		prompt := s.prompt(tail)
		estimated := llm.EstimateTokens(prompt, defs)
		projected := max(estimated, s.lastPromptActual+estimated-s.lastPromptEstimate) + e.outputTokens
		if fixed == nil && projected >= e.contextWindow*prunePercent/100 {
			changed, err := s.compactPrompt(ctx, projected)
			if err != nil {
				return result, err
			}
			if changed {
				active, tail, err = s.stepInputs(ctx, fixed)
				if err != nil {
					return result, err
				}
				defs, names = toolDefinitions(active)
				prompt = s.prompt(tail)
				estimated = llm.EstimateTokens(prompt, defs)
				projected = estimated + e.outputTokens
			}
		}
		if projected > e.contextWindow {
			return result, ErrContextLimit
		}

		s.emit(s.progress.OnPhase, ProgressEvent{Label: "Thinking"})
		result.Iterations++
		s.budget.iterations++
		resp, err := e.complete(ctx, e.client, llm.ChatRequest{
			Model: e.model, Messages: prompt, Tools: defs, MaxTokens: e.outputTokens, Temperature: &e.temperature,
		}, s.budget, true)
		if err != nil {
			return result, err
		}
		s.lastPromptEstimate, s.lastPromptActual = estimated, resp.Usage.PromptTokens

		message := resp.Message
		message.Role = "assistant"
		text := strings.TrimSpace(messageText(message))
		switch {
		case resp.Refusal || message.Refusal != "" || resp.FinishReason == "content_filter":
			result.Text, result.Refusal = text, true
			if result.Text == "" {
				result.Text = message.Refusal
			}
			return result, s.saveTerminal(ctx, result.Text, ErrRefusal)
		case resp.Truncated || resp.FinishReason == "length":
			result.Text, result.Truncated = text, true
			return result, s.saveTerminal(ctx, result.Text, ErrTruncated)
		case len(message.ToolCalls) > 0:
			message.ToolCalls = s.callIDs(message.ToolCalls)
			if err := s.executeCalls(ctx, active, names, message); err != nil {
				return result, err
			}
			continue
		case text == "":
			return result, ErrEmptyResponse
		}

		if err := s.append(ctx, historyRecord{
			row: store.Message{TurnID: s.turnID, Kind: "assistant"}, msg: message,
		}); err != nil {
			return result, err
		}
		if s.handle != nil && s.handle.pending() {
			accepted, err := s.drain(ctx)
			if err != nil {
				return result, err
			}
			if accepted > 0 {
				continue
			}
		}
		if pendingTodos(s.todos) && nudges < 2 {
			nudges++
			if err := s.appendInput(ctx, "resource", "[Some todos are still pending or in progress. Continue the work, or explain what is blocking it.]", "", nil); err != nil {
				return result, err
			}
			continue
		}
		if s.handle == nil || s.handle.TryFinish() {
			result.Text = text
			return result, ctx.Err()
		}
	}
	return result, ErrIterations
}

func pendingTodos(todos []TodoItem) bool {
	for _, todo := range todos {
		if todo.Status == "pending" || todo.Status == "in_progress" {
			return true
		}
	}
	return false
}

func (s *runState) saveTerminal(ctx context.Context, text string, cause error) error {
	if text == "" {
		switch {
		case errors.Is(cause, context.Canceled):
			text = "Run canceled."
		case errors.Is(cause, context.DeadlineExceeded):
			text = "Run timed out."
		default:
			text = "Run failed."
		}
	}
	return errors.Join(cause, s.append(ctx, historyRecord{
		row: store.Message{TurnID: s.turnID, Kind: "assistant"},
		msg: llm.Message{Role: "assistant", Content: text},
	}))
}

func messageText(message llm.Message) string {
	if len(message.Parts) == 0 {
		return message.Content
	}
	var parts []string
	for _, part := range message.Parts {
		if part.Text != "" {
			parts = append(parts, part.Text)
		}
	}
	if len(parts) == 0 {
		return message.Content
	}
	return strings.Join(parts, "\n")
}

func (s *runState) prompt(tail string) []llm.Message {
	messages := []llm.Message{{Role: "system", Content: s.system}}
	messages = append(messages, projectedHistory(s.history)...)
	if s.engine.provider == llm.ProviderGemini {
		// Gemini coalesces consecutive user messages. Keep the envelope in
		// its own text part so a dynamic tail cannot change its text.
		for i, message := range messages {
			if message.Role == "user" && len(message.Parts) == 0 && message.Content != "" {
				messages[i].Parts = []llm.ContentPart{{Type: "text", Text: message.Content}}
				messages[i].Content = ""
			}
		}
	}
	if tail != "" {
		messages = append(messages, llm.Message{Role: "user", Content: tail})
	}
	return messages
}

func (s *runState) compactPrompt(ctx context.Context, projected int) (bool, error) {
	e := s.engine
	pruned := pruneHistory(s.history, projected, e.contextWindow, e.recentTurns, s.activeSkills)
	if pruned.reclaimed > 0 {
		linkRemainingRefs(s.history, pruned.history)
		if err := e.replaceHistory(ctx, s.scope.SessionID, pruned.history); err != nil {
			return false, err
		}
		var err error
		s.history, err = e.loadHistory(ctx, s.scope.SessionID)
		if err != nil {
			return false, err
		}
		projected -= pruned.reclaimed
	}
	compacted := false
	if projected >= e.contextWindow*prunePercent/100 {
		var err error
		s.history, _, compacted, err = e.compact(ctx, s.scope.SessionID, s.history, projected, s.turnID, false, s.budget)
		if err != nil {
			return false, err
		}
		if compacted {
			s.system = findSnapshot(s.history).msg.Content
		}
	}
	if compacted || pruned.reclaimed > 0 {
		s.lastPromptActual, s.lastPromptEstimate = 0, 0
	}
	return compacted || pruned.reclaimed > 0, nil
}

func (s *runState) stepInputs(ctx context.Context, fixed map[string]mountedTool) (map[string]mountedTool, string, error) {
	if fixed != nil {
		return fixed, BuildDynamicTail(TailContext{Todos: s.todos}), nil
	}
	session, err := s.engine.session(ctx, s.scope.SessionID)
	if err != nil {
		return nil, "", err
	}
	active, err := s.engine.sessionTools(ctx, session)
	if findSnapshot(s.history).MemoryPreload {
		delete(active, "memory_read")
	}
	return filterTools(active, s.scope.AllowedTools), BuildDynamicTail(TailContext{
		ContextMD: session.ContextMD, Todos: s.todos,
	}), err
}

func filterTools(active map[string]mountedTool, allowed []string) map[string]mountedTool {
	if allowed == nil {
		return active
	}
	filtered := make(map[string]mountedTool)
	for _, name := range allowed {
		if tool, ok := active[name]; ok {
			filtered[name] = tool
		}
	}
	return filtered
}

func (e *Engine) sessionTools(ctx context.Context, session store.Session) (map[string]mountedTool, error) {
	opened, err := e.packs.opened(session)
	if err != nil {
		return nil, err
	}
	active, err := e.packs.toolsFor(ctx, opened)
	if err != nil {
		return nil, err
	}
	delete(active, "finish_task")
	active["open_pack"] = mountedTool{tool: packLoader}
	if _, ok := active["update_todos"]; ok || e.packs.always["interact"] != nil || slices.Contains(opened, "interact") {
		active["update_todos"] = mountedTool{tool: todoUpdater, pack: "interact"}
	}
	if _, ok := active["delegate"]; ok || e.packs.always["delegate"] != nil || slices.Contains(opened, "delegate") {
		active["delegate"] = mountedTool{tool: newDelegateTool(), pack: "delegate"}
	}
	return active, nil
}

func toolDefinitions(active map[string]mountedTool) ([]llm.ToolDef, []string) {
	names := slices.Sorted(maps.Keys(active))
	defs := make([]llm.ToolDef, 0, len(names))
	for _, name := range names {
		tool := active[name].tool
		defs = append(defs, llm.ToolDef{Type: "function", Function: llm.FunctionDef{
			Name: name, Description: tool.Description(), Parameters: tool.Parameters(),
		}})
	}
	return defs, names
}

func (s *runState) callIDs(calls []llm.ToolCall) []llm.ToolCall {
	used := make(map[string]bool)
	for _, r := range s.history {
		for _, call := range r.msg.ToolCalls {
			used[call.ID] = true
		}
	}
	calls = slices.Clone(calls)
	for i := range calls {
		if calls[i].ID == "" || used[calls[i].ID] {
			calls[i].ID = "call_" + uuid.NewString()
		}
		if calls[i].Type == "" {
			calls[i].Type = "function"
		}
		used[calls[i].ID] = true
	}
	return calls
}

type callOutcome struct {
	result policy.ToolResult
	err    error
	effect toolEffect
}

type toolEffect struct {
	skill     bool
	usedPacks []string
	category  string
	todos     []TodoItem
	plan      bool
}

type toolContext struct {
	run    *runState
	active map[string]mountedTool
	effect *toolEffect
}

type toolContextKey struct{}

func (s *runState) executeCalls(ctx context.Context, active map[string]mountedTool, names []string, message llm.Message) error {
	e := s.engine
	registered := make([]policy.Tool, 0, len(names))
	for _, name := range names {
		registered = append(registered, active[name].tool)
	}
	cfg := e.policy
	if send := cfg.SendApproval; send != nil {
		cfg.SendApproval = func(ctx context.Context, request policy.ApprovalRequest) (string, error) {
			s.emit(s.progress.OnWaiting, ProgressEvent{Label: request.Tool, Status: "approval"})
			return send(ctx, request)
		}
	}
	dispatcher, err := policy.NewToolDispatcher(cfg, registered...)
	if err != nil {
		return err
	}

	assistant := historyRecord{row: store.Message{TurnID: s.turnID, Kind: "assistant"}, msg: message}
	replies := []historyRecord{assistant}
	var resources []historyRecord
	stuck := false
	calls := message.ToolCalls
	for start := 0; start < len(calls); {
		if err := ctx.Err(); err != nil {
			if start == 0 {
				return err
			}
			for _, call := range calls[start:] {
				reply, _ := s.toolReply(ctx, call, callOutcome{err: &policy.ErrorEnvelope{
					Category: policy.Timeout, Message: "Tool call canceled before execution.",
				}})
				replies = append(replies, reply)
			}
			break
		}
		end := start + 1
		if canParallel(calls[start], active) {
			inline := inlineBudget(calls[start].Function.Name)
			for end < len(calls) && end-start < e.maxParallel && canParallel(calls[end], active) {
				inline += inlineBudget(calls[end].Function.Name)
				if inline > parallelInlineCap {
					break
				}
				end++
			}
		}

		outcomes := s.dispatchBatch(ctx, dispatcher, active, names, calls[start:end])
		for i, outcome := range outcomes {
			call := calls[start+i]
			if mounted, ok := active[call.Function.Name]; ok && mounted.pack != "" {
				replies[0].UsedPacks = append(replies[0].UsedPacks, mounted.pack)
			}
			replies[0].UsedPacks = append(replies[0].UsedPacks, outcome.effect.usedPacks...)
			if outcome.effect.plan {
				s.todos = outcome.effect.todos
				s.emit(s.progress.OnPlanUpdated, ProgressEvent{Label: "Todos updated", Todos: slices.Clone(s.todos)})
			}
			if outcome.effect.skill {
				s.activeSkills[call.ID] = true
			}
			reply, resource := s.toolReply(ctx, call, outcome)
			replies = append(replies, reply)
			if len(resource.msg.Parts) > 0 {
				resources = append(resources, resource)
			}
			if s.repeatedFailure(call, outcome.err) {
				stuck = true
			}
		}
		start = end
	}
	replies[0].UsedPacks = sortedUniqueCopy(replies[0].UsedPacks)
	if err := s.appendGroup(ctx, append(replies, resources...)); err != nil {
		return err
	}
	if stuck {
		return ErrRepeatedTool
	}
	return ctx.Err()
}

func canParallel(call llm.ToolCall, active map[string]mountedTool) (safe bool) {
	defer func() {
		if recover() != nil {
			safe = false
		}
	}()
	mounted, exists := active[call.Function.Name]
	if !exists || call.Function.Name == "ask_user" {
		return false
	}
	if _, control := mounted.tool.(controlTool); control {
		return false
	}
	meta := mounted.tool.Meta()
	if !meta.ReadOnly || !meta.Idempotent || meta.UntrustedMCP {
		return false
	}
	if classifier, ok := mounted.tool.(policy.ActionClassifier); ok {
		raw := json.RawMessage(call.Function.Arguments)
		if !json.Valid(raw) {
			return false
		}
		action, err := classifier.ClassifyAction(raw)
		return err == nil && action.Meta.ReadOnly && action.Meta.Idempotent && !action.Meta.UntrustedMCP && !action.CrossDomain
	}
	return true
}

func (s *runState) dispatchBatch(ctx context.Context, dispatcher *policy.ToolDispatcher, active map[string]mountedTool, names []string, calls []llm.ToolCall) []callOutcome {
	outcomes := make([]callOutcome, len(calls))
	var group sync.WaitGroup
	for i, call := range calls {
		name := call.Function.Name
		s.emit(s.progress.OnToolStart, ProgressEvent{Label: name})
		if name == "ask_user" {
			s.emit(s.progress.OnWaiting, ProgressEvent{Label: name, Status: "input"})
		}
		invoke := func() {
			req := s.scope
			req.Tool, req.Args, req.AllowedTools = name, call.Function.Arguments, names
			callCtx := context.WithValue(ctx, toolContextKey{}, &toolContext{s, active, &outcomes[i].effect})
			callCtx = tools.WithScope(callCtx, tools.Scope{
				SessionID: req.SessionID, RoomID: req.RoomID, ThreadID: req.ThreadID,
				RunID: req.RunID, Unattended: req.Unattended,
			})
			callCtx = cron.WithScope(callCtx, cron.Scope{
				SessionID: req.SessionID, RoomID: req.RoomID, ThreadID: req.ThreadID, OwnerID: s.requester, Admin: s.admin,
			})
			outcomes[i].result, outcomes[i].err = dispatcher.Dispatch(callCtx, req)
		}
		if len(calls) == 1 {
			invoke()
		} else {
			group.Go(invoke)
		}
	}
	group.Wait()
	for i, call := range calls {
		status, detail := "done", ""
		if err := outcomes[i].err; err != nil {
			status, detail = "error", truncateUTF8(err.Error(), 240)
		}
		s.emit(s.progress.OnToolEnd, ProgressEvent{Label: call.Function.Name, Status: status, Detail: detail})
	}
	return outcomes
}

func (s *runState) repeatedFailure(call llm.ToolCall, err error) bool {
	args := call.Function.Arguments
	var value any
	decoder := json.NewDecoder(strings.NewReader(args))
	decoder.UseNumber()
	if json.Valid([]byte(args)) && decoder.Decode(&value) == nil {
		if canonical, err := json.Marshal(value); err == nil {
			args = string(canonical)
		}
	}
	key := call.Function.Name + "\x00" + args
	if err == nil {
		delete(s.failures, key)
		return false
	}
	s.failures[key]++
	return s.failures[key] >= 3
}

func (s *runState) toolReply(ctx context.Context, call llm.ToolCall, outcome callOutcome) (historyRecord, historyRecord) {
	name, result := call.Function.Name, outcome.result
	if outcome.err != nil {
		envelope := policy.ErrorEnvelope{Category: policy.Internal, Message: outcome.err.Error()}
		var classified *policy.ErrorEnvelope
		if errors.As(outcome.err, &classified) && classified != nil {
			envelope = *classified
		}
		if outcome.effect.category != "" {
			envelope.Category = outcome.effect.category
		}
		envelope.Message = truncateUTF8(envelope.Message, 1024)
		envelope.Hint = truncateUTF8(envelope.Hint, 512)
		data, _ := json.Marshal(envelope)
		result.Text = string(data)
	}
	storage, sessionID := s.engine.store, s.scope.SessionID
	resource, imageRefs, notices := s.vision.toolImages(ctx, storage, sessionID, result.Parts, s.pinFile)
	switch {
	case outcome.effect.skill:
	case name == "file_read":
		result = truncateResult(ctx, storage, sessionID, name, result)
		if note := strings.Join(notices, "\n"); note != "" {
			if len(result.Text)+len(note)+1 <= filePageBytes {
				result.Text = strings.TrimSpace(result.Text + "\n" + note)
			} else {
				resource.Parts = append(resource.Parts, llm.ContentPart{Type: "text", Text: note})
			}
		}
	default:
		result = truncateResult(ctx, storage, sessionID, name, result, notices...)
	}

	var refs []string
	for _, value := range result.Resources {
		ref, ok := strings.CutPrefix(value, attachmentPrefix)
		if !ok {
			continue
		}
		file, _, err := storage.OpenStaged(ctx, sessionID, ref)
		if err == nil {
			file.Close()
			refs = append(refs, ref)
		}
	}
	refs = sortedUniqueCopy(refs)
	s.pinFiles(refs)
	if result.Text == "" {
		result.Text = "[Tool returned no text]"
	}
	return historyRecord{
			row: store.Message{TurnID: s.turnID, Kind: "tool_result", Refs: refs},
			msg: llm.Message{Role: "tool", ToolCallID: call.ID, Content: result.Text},
		}, historyRecord{
			row: store.Message{TurnID: s.turnID, Kind: "resource", Refs: imageRefs},
			msg: resource,
		}
}

func (s *runState) pinFiles(refs []string) {
	for _, ref := range refs {
		s.pinFile(ref)
	}
}

func (s *runState) pinFile(ref string) {
	s.engine.store.Pin(ref)
	s.pinned = append(s.pinned, ref)
}

func (s *runState) releaseFiles() {
	for _, ref := range s.pinned {
		s.engine.store.Unpin(ref)
	}
}

func (e *Engine) RunSubAgent(ctx context.Context, req SubAgentRequest) (string, error) {
	if strings.TrimSpace(req.Task) == "" {
		return "", errors.New("sub-agent task is required")
	}
	var scope policy.DispatchRequest
	var active map[string]mountedTool
	var budget *runBudget
	admin := false
	depth := max(1, req.Depth)
	caller, _ := ctx.Value(toolContextKey{}).(*toolContext)
	if caller != nil {
		parent := caller.run
		scope, active, budget, admin = parent.scope, caller.active, parent.budget, parent.admin
		depth = parent.depth + 1
		req.Progress = parent.progress
	} else {
		if depth > e.maxDepth {
			return "", ErrDelegateDepth
		}
		if req.SessionID == "" {
			return "", errors.New("session ID is required")
		}
		handle, claimed := Claim(ctx, req.SessionID)
		if !claimed {
			return "", claimError(ctx)
		}
		defer handle.Close()
		handle.TryFinish()
		ctx = handle.Context()
		session, err := e.session(ctx, req.SessionID)
		if err != nil {
			return "", err
		}
		active, err = e.sessionTools(ctx, session)
		if err != nil {
			return "", err
		}
		// An independent caller has to supply a parent capability set.
		active = filterTools(active, append([]string{}, req.ParentTools...))
		isCron := req.Cron || cron.InCronContext(ctx)
		scope = policy.DispatchRequest{
			SessionID: session.ID, RoomID: session.RoomID, ThreadID: session.ThreadID,
			ApproverID: req.ApproverID, Unattended: req.Unattended || isCron, Cron: isCron,
			RunID: uuid.NewString(),
		}
	}
	if depth > e.maxDepth {
		return "", ErrDelegateDepth
	}
	if req.Timeout <= 0 {
		req.Timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, min(e.timeout, req.Timeout))
	defer cancel()
	scope.ParentTools = slices.Sorted(maps.Keys(active))
	active = filterTools(active, req.AllowedTools)
	run := e.newRun(scope, req.Progress)
	run.depth, run.admin = depth, admin
	if caller != nil {
		run.requester = caller.run.requester
	}
	run.turnID = uuid.NewString()
	if budget != nil {
		run.budget = budget
		run.vision = caller.run.vision
	}
	defer run.releaseFiles()
	run.system = BuildSubAgentSystemPrompt(req.TaskContext, slices.Sorted(maps.Keys(active)))
	run.history = []historyRecord{{
		row: store.Message{TurnID: run.turnID, Kind: "user_input"},
		msg: llm.Message{Role: "user", Content: req.Task},
	}}
	result, err := run.loop(ctx, min(e.maxIterations, positiveOr(req.MaxIterations, 10)), active)
	if caller != nil {
		for _, record := range run.history {
			caller.effect.usedPacks = append(caller.effect.usedPacks, record.UsedPacks...)
		}
	}
	return result.Text, err
}

func (e *Engine) SummarizeNow(ctx context.Context, sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("session ID is required")
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	handle, claimed := Claim(ctx, sessionID)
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
	handle, claimed := Claim(ctx, sessionID)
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

var packLoader = controlTool{
	name: "open_pack", description: "Open an on-demand tool pack, skill, or workflow.",
	meta:   policy.ToolMeta{ReadOnly: true, Idempotent: true, Risk: policy.Low},
	schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","minLength":1}}}`),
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
	name: "update_todos", description: "Replace the active run's todo list.",
	meta:   policy.ToolMeta{ReadOnly: true, Idempotent: true, Risk: policy.Low},
	schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["items"],"properties":{"items":{"type":"array","maxItems":32,"items":{"type":"object","additionalProperties":false,"required":["task","status"],"properties":{"task":{"type":"string","minLength":1},"status":{"type":"string","enum":["pending","in_progress","done"]}}}}}}`),
	execute: func(_ context.Context, caller *toolContext, raw json.RawMessage) (policy.ToolResult, error) {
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
		caller.effect.todos, caller.effect.plan = args.Items, true
		return policy.ToolResult{Text: "Updated the run's todos."}, nil
	},
}

func newDelegateTool() controlTool {
	return controlTool{
		name: "delegate", description: "Run a sub-agent for a bounded task using parent-authorized tools.",
		meta:   policy.ToolMeta{Risk: policy.Medium, Timeout: 300 * time.Second},
		schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["task"],"properties":{"task":{"type":"string","minLength":1},"allowed_packs":{"type":"array","items":{"type":"string"}},"timeout_seconds":{"type":"integer","minimum":1,"maximum":300},"max_iterations":{"type":"integer","minimum":1,"maximum":20}}}`),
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

// DispatchWorkflowTool applies the workflow caller's session and parent capabilities.
func (e *Engine) DispatchWorkflowTool(ctx context.Context, scope policy.DispatchRequest, name, raw string) (policy.ToolResult, error) {
	if name == "workflow_run" {
		return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "Nested workflow runs are unavailable."}
	}
	caller, _ := ctx.Value(toolContextKey{}).(*toolContext)
	if caller != nil {
		scope = caller.run.scope
		scope.AllowedTools = slices.Sorted(maps.Keys(caller.active))
		if tool := caller.active[name].tool; tool != nil {
			dispatcher, err := policy.NewToolDispatcher(e.policy, tool)
			if err != nil {
				return policy.ToolResult{}, err
			}
			scope.Tool, scope.Args = name, raw
			if name == "open_pack" || name == "delegate" || name == "update_todos" {
				return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "This runtime control is unavailable inside a workflow."}
			}
			return cron.Dispatch(ctx, dispatcher, scope)
		}
	}
	session, err := e.session(ctx, scope.SessionID)
	if err != nil {
		return policy.ToolResult{}, err
	}
	active, err := e.sessionTools(ctx, session)
	if err != nil {
		return policy.ToolResult{}, err
	}
	tool := active[name].tool
	if tool == nil || name == "delegate" || name == "update_todos" {
		return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.NotFound, Message: "Tool is unavailable in this workflow session."}
	}
	if name == "open_pack" {
		tool = tools.NewOpenPack(e.availablePacks, func(ctx context.Context, name string) (string, error) {
			outcome, err := e.packs.OpenPack(ctx, scope.SessionID, name)
			return outcome.Result.Text, err
		})
	}
	d, err := policy.NewToolDispatcher(e.policy, tool)
	if err != nil {
		return policy.ToolResult{}, err
	}
	scope.Tool, scope.Args = name, raw
	ctx = tools.WithScope(ctx, tools.Scope{SessionID: scope.SessionID, RoomID: scope.RoomID, ThreadID: scope.ThreadID, RunID: scope.RunID, Unattended: scope.Unattended})
	return cron.Dispatch(ctx, d, scope)
}

func (e *Engine) availablePacks(context.Context) []string {
	var names []string
	for _, entry := range e.packs.BuildPackIndex() {
		switch entry.Kind {
		case "skill":
			names = append(names, entry.Name, "skill:"+entry.Name)
		case "workflow":
			names = append(names, "workflow:"+entry.Name)
		default:
			names = append(names, entry.Name)
		}
	}
	return names
}
