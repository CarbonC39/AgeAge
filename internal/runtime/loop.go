package runtime

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/store"
)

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

	pendingFinal *llm.Message

	progress           ProgressCallbacks
	progressMu         *sync.Mutex
	activeSkills       map[string]bool
	failures           map[string]int
	pinned             []string
	dispatcher         *policy.ToolDispatcher
	dispatcherNames    []string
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
		engine: e, scope: scope, turnID: scope.RunID, progress: progress, progressMu: &sync.Mutex{},
		budget: &runBudget{}, activeSkills: make(map[string]bool), failures: make(map[string]int),
		vision: newVisionGuard(e.multimodal.Vision, e.multimodal.MaxAttachmentBytes, e.multimodal.MaxTurnAttachmentBytes),
	}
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
	if len(inputs) > 0 && s.pendingFinal != nil {
		if err := s.appendAssistant(ctx, *s.pendingFinal); err != nil {
			return 0, err
		}
		s.pendingFinal = nil
	}
	for _, input := range inputs {
		if err := s.appendInput(ctx, "steering", inputText(input.Text, input.Attachments), input.EventID, input.Attachments); err != nil {
			return 0, err
		}
	}
	return len(inputs), ctx.Err()
}

func (e *Engine) complete(ctx context.Context, client LLMClient, req llm.ChatRequest, budget *runBudget, main bool, onStart func()) (*llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	estimated := llm.EstimateTokens(req.Messages, req.Tools)
	budget.mu.Lock()
	remaining := e.maxTokens - budget.tokens - budget.reserved - estimated
	if remaining <= 0 {
		budget.mu.Unlock()
		return nil, ErrRunTokens
	}
	req.MaxTokens = min(req.MaxTokens, remaining)
	reservation := estimated + req.MaxTokens
	budget.reserved += reservation
	budget.mu.Unlock()
	if onStart != nil {
		onStart()
	}
	response, err := client.Complete(ctx, req)
	budget.mu.Lock()
	defer budget.mu.Unlock()
	budget.reserved -= reservation
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, &EmptyResponseError{Stage: "nil_response"}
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
	return response, ctx.Err()
}

func (s *runState) loop(ctx context.Context, iterationLimit int, fixed map[string]mountedTool) (result TurnResult, err error) {
	e := s.engine
	result.TurnID = s.turnID
	s.budget.mu.Lock()
	startTokens := s.budget.tokens
	s.budget.mu.Unlock()
	defer func() {
		s.budget.mu.Lock()
		defer s.budget.mu.Unlock()
		result.Tokens = s.budget.tokens - startTokens
		result.Usage = s.budget.usage.Snapshot()
	}()
	// Keep the last candidate if the follow-up response cannot be used.
	defer func() {
		if err != nil && s.pendingFinal != nil {
			if saveErr := s.appendAssistant(ctx, *s.pendingFinal); saveErr != nil {
				err = errors.Join(err, saveErr)
			}
			s.pendingFinal = nil
		}
	}()
	nudges := 0

	for result.Iterations < iterationLimit {
		if _, err := s.drain(ctx); err != nil {
			return result, err
		}
		if len(s.history) > 0 && s.history[len(s.history)-1].msg.Role == "assistant" {
			return result, &EmptyResponseError{Stage: "history_tail", Iteration: result.Iterations + 1, LastRole: "assistant"}
		}
		active, tail, err := s.stepInputs(ctx, fixed)
		if err != nil {
			return result, err
		}
		defs, names := toolDefinitions(active)
		prompt := s.prompt(tail)
		if len(prompt) > 0 && prompt[len(prompt)-1].Role == "assistant" {
			return result, &EmptyResponseError{Stage: "prompt_tail", Iteration: result.Iterations + 1, LastRole: "assistant"}
		}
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

		resp, err := e.complete(ctx, e.client, llm.ChatRequest{
			Model: e.model, Messages: prompt, Tools: defs, MaxTokens: e.outputTokens, Temperature: &e.temperature,
		}, s.budget, true, func() {
			result.Iterations++
			s.emit(s.progress.OnPhase, ProgressEvent{Label: "Thinking"})
		})
		if err != nil {
			var empty *EmptyResponseError
			if errors.As(err, &empty) && empty != nil {
				detail := *empty
				detail.Iteration = result.Iterations
				return result, &detail
			}
			return result, err
		}
		s.lastPromptEstimate, s.lastPromptActual = estimated, resp.Usage.PromptTokens

		s.budget.mu.Lock()
		overBudget := s.budget.tokens > e.maxTokens
		s.budget.mu.Unlock()

		message := resp.Message
		message.Role = "assistant"
		text := strings.TrimSpace(messageText(message))
		if overBudget && len(message.ToolCalls) > 0 {
			return result, ErrRunTokens
		}
		s.pendingFinal = nil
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
			return result, &EmptyResponseError{Stage: "empty_final_text", Iteration: result.Iterations, FinishReason: resp.FinishReason}
		}

		if s.handle != nil && s.handle.pending() {
			if err := s.appendAssistant(ctx, message); err != nil {
				return result, err
			}
			accepted, err := s.drain(ctx)
			if err != nil {
				return result, err
			}
			if accepted > 0 {
				continue
			}
		} else if result.Iterations < iterationLimit && !overBudget && pendingTodos(s.todos) && nudges < 2 {
			nudges++
			s.pendingFinal = &message
			continue
		} else if err := s.appendAssistant(ctx, message); err != nil {
			return result, err
		}
		if s.handle == nil || s.handle.TryFinish() {
			result.Text = text
			return result, ctx.Err()
		}
	}
	return result, ErrIterations
}

func (s *runState) appendAssistant(ctx context.Context, message llm.Message) error {
	return s.append(ctx, historyRecord{
		row: store.Message{TurnID: s.turnID, Kind: "assistant"}, msg: message,
	})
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
	if len(s.history) > 0 && s.history[len(s.history)-1].msg.Role == "assistant" {
		return cause
	}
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
	if s.pendingFinal != nil {
		messages = append(messages, *s.pendingFinal)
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
	if projected >= e.contextWindow*hardPrunePercent/100 || (pruned.reclaimed > 0 && projected >= e.contextWindow*prunePercent/100) {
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
	tail := TailContext{Todos: s.todos, RemindPendingTodos: s.pendingFinal != nil}
	if fixed != nil {
		return fixed, BuildDynamicTail(tail), nil
	}
	session, err := s.engine.session(ctx, s.scope.SessionID)
	if err != nil {
		return nil, "", err
	}
	active, err := s.engine.sessionTools(ctx, session)
	if err != nil {
		return nil, "", err
	}
	tail.ContextMD = session.ContextMD
	return filterTools(active, s.scope.AllowedTools), BuildDynamicTail(tail), nil
}

// filterTools inherits the mounted set for nil and intersects it with any explicit list. An empty list allows none.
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
		active["delegate"] = mountedTool{tool: e.delegateTool, pack: "delegate"}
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
