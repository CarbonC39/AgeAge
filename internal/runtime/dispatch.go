package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/store"

	"github.com/google/uuid"
)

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
	result   policy.ToolResult
	err      error
	effect   toolEffect
	executed bool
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
	if s.dispatcher == nil || !slices.Equal(s.dispatcherNames, names) {
		registered := make([]policy.Tool, 0, len(names))
		for _, name := range names {
			registered = append(registered, active[name].tool)
		}
		dispatcher, err := e.dispatcher.WithTools(registered...)
		if err != nil {
			return err
		}
		s.dispatcher, s.dispatcherNames = dispatcher, names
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

		outcomes := s.dispatchBatch(ctx, s.dispatcher, active, names, calls[start:end])
		for i, outcome := range outcomes {
			call := calls[start+i]
			if mounted, ok := active[call.Function.Name]; ok && mounted.pack != "" {
				replies[0].UsedPacks = append(replies[0].UsedPacks, mounted.pack)
			}
			replies[0].UsedPacks = append(replies[0].UsedPacks, outcome.effect.usedPacks...)
			if outcome.effect.plan {
				s.todos = outcome.effect.todos
				s.planUpdated, s.toolAfterPlan = true, false
				s.emit(s.progress.OnPlanUpdated, ProgressEvent{Todos: slices.Clone(s.todos)})
			} else if s.planUpdated && outcome.executed {
				s.toolAfterPlan = true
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

func canParallel(call llm.ToolCall, active map[string]mountedTool) bool {
	mounted, exists := active[call.Function.Name]
	if !exists || call.Function.Name == "ask_user" {
		return false
	}
	if _, control := mounted.tool.(controlTool); control {
		return call.Function.Name == "delegate"
	}
	return isReadOnlyIdempotent(mounted.tool, json.RawMessage(call.Function.Arguments))
}

func isReadOnlyIdempotent(tool policy.Tool, raw json.RawMessage) (safe bool) {
	defer func() {
		if recover() != nil {
			safe = false
		}
	}()
	meta := tool.Meta()
	if !meta.ReadOnly || !meta.Idempotent || meta.UntrustedMCP {
		return false
	}
	if classifier, ok := tool.(policy.ActionClassifier); ok {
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
		progressID := call.ID
		if s.depth > 0 {
			progressID = s.turnID + ":" + call.ID
		}
		s.emit(s.progress.OnToolStart, ProgressEvent{ID: progressID, Label: name, Detail: toolHint(name, call.Function.Arguments)})
		if name == "ask_user" {
			s.emit(s.progress.OnWaiting, ProgressEvent{Label: name, Status: "input"})
		}
		invoke := func() {
			req := s.scope
			req.Tool, req.Args, req.AllowedTools = name, call.Function.Arguments, names
			req.OnExecute = func() { outcomes[i].executed = true }
			callCtx := context.WithValue(ctx, toolContextKey{}, &toolContext{s, active, &outcomes[i].effect})
			callCtx = policy.WithCallerScope(callCtx, policy.CallerScope{
				SessionID: req.SessionID, RoomID: req.RoomID, ThreadID: req.ThreadID, OwnerID: s.requester, Admin: s.admin,
			})
			outcomes[i].result, outcomes[i].err = dispatcher.Dispatch(callCtx, req)
			status, detail := "done", ""
			if err := outcomes[i].err; err != nil {
				failure := RunFailure(err)
				status, detail = "error", failure.Message
				if name == "bash" {
					detail = failure.Category
				}
			}
			s.emit(s.progress.OnToolEnd, ProgressEvent{ID: progressID, Label: name, Status: status, Detail: detail})
		}
		if len(calls) == 1 {
			invoke()
		} else {
			group.Go(invoke)
		}
	}
	group.Wait()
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
	var refErr error
	for _, value := range result.Resources {
		ref, ok := strings.CutPrefix(value, attachmentPrefix)
		if !ok {
			continue
		}
		file, _, err := storage.OpenStaged(ctx, sessionID, ref)
		if err == nil {
			file.Close()
			refs = append(refs, ref)
		} else if refErr == nil {
			refErr = err
		}
	}
	if refErr != nil {
		resource.Parts = append(resource.Parts, llm.ContentPart{Type: "text", Text: "[Could not open one or more tool attachments: " + failureNotice(refErr) + "]"})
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
