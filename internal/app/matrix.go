package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"ageage/internal/cron"
	"ageage/internal/ctl"
	"ageage/internal/llm"
	"ageage/internal/matrix"
	"ageage/internal/policy"
	"ageage/internal/runtime"
	"ageage/internal/store"
	"ageage/internal/tools"
	"ageage/internal/workflow"

	"github.com/google/uuid"
)

type matrixCallbacks struct{ *application }

var (
	_ matrix.RuntimeCallbacks  = matrixCallbacks{}
	_ matrix.ApprovalCallbacks = matrixCallbacks{}
	_ matrix.AskUserCallbacks  = matrixCallbacks{}
)

func (a *application) newMatrix(ctx context.Context) (*matrix.Engine, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cb := matrixCallbacks{a}
	return matrix.NewEngine(a.ctx, matrix.EngineOptions{Config: a.matrixIdentity, Multimodal: a.active.Load().cfg.Multimodal,
		AgentName: a.active.Load().cfg.Agent.Name,
		Store:     a.db, Runtime: cb, Approvals: cb, AskUser: cb, Logger: a.log,
		AccountKey: a.matrixIdentity.Homeserver + "|" + a.matrixIdentity.UserID})
}

type fileDescriptor struct {
	Path    string `json:"path"`
	MIME    string `json:"mime"`
	Bytes   int64  `json:"bytes"`
	Caption string `json:"caption"`
}

type executionScope struct {
	dispatch           policy.DispatchRequest
	requester, replyTo string
	matrix             bool
	mu                 sync.Mutex
	files              []fileDescriptor
	notifications      []string
	pins               []string
	attachments        []store.StagedFile
	usage              llm.UsageTracker
}

type executionKey struct{}

func withRunScope(ctx context.Context, scope *executionScope) context.Context {
	return context.WithValue(ctx, executionKey{}, scope)
}

func runScope(ctx context.Context) *executionScope {
	if scope, ok := ctx.Value(executionKey{}).(*executionScope); ok {
		return scope
	}
	return &executionScope{dispatch: policy.DispatchRequest{Unattended: true}}
}

func (a *application) sendApproval(ctx context.Context, req policy.ApprovalRequest) (string, error) {
	s := a.active.Load()
	if a.matrix == nil || !runScope(ctx).matrix || cron.InCronContext(ctx) ||
		s.policyCfg.PolicyVersion != req.PolicyVersion {
		return "", errors.New("interactive approval is unavailable")
	}
	card := matrix.ApprovalCardData{RequestID: req.RequestID, Tool: req.Tool, ActionSummary: req.Summary,
		AllowAlways: req.AllowAlways}
	if req.Tool == "bash" {
		card.WritableMounts = s.cfg.Sandbox.RW
	}
	if req.Tool == "file_write" || req.Tool == "file_edit" || req.Tool == "file_delete" {
		if info, err := os.Stat(req.CanonicalScope); err == nil {
			card.OverwriteBytes = info.Size()
		}
	}
	return a.matrix.SendFormatted(ctx, req.RoomID, req.ThreadID, runScope(ctx).replyTo,
		req.RunID+req.RequestID, matrix.FormatApprovalCard(card))
}

func (cb matrixCallbacks) PendingCardThread(room, eventID string) (string, bool) {
	return cb.approvals.PendingCardThread(room, eventID)
}

func (cb matrixCallbacks) ResolveReply(room, thread, session, sender, replyTo, text string) (bool, string) {
	if !matrix.IsApprovalReply(replyTo, text) || !cb.approvals.IsApprover(sender) || !cb.approvals.HasPending(room, thread, session) {
		return false, ""
	}
	if len(strings.Fields(text)) == 1 {
		if target, ok := cb.PendingCardThread(room, replyTo); !ok || target != thread {
			return false, ""
		}
	}
	err := cb.approvals.Resolve(policy.ApprovalReply{RoomID: room, ThreadID: thread, SessionID: session,
		SenderID: sender, ReplyToEventID: replyTo, Body: text})
	if err == nil {
		return true, ""
	}
	var envelope *policy.ErrorEnvelope
	if errors.As(err, &envelope) {
		if envelope.Hint != "" {
			return true, envelope.Hint
		}
		return true, envelope.Message
	}
	return false, ""
}

type askKey struct{ room, thread, session, sender string }
type pendingAsk struct {
	answer    chan matrix.TurnInput
	delivered bool
	scope     *executionScope
	ctx       context.Context
}
type askBridge struct {
	mu      sync.Mutex
	pending map[askKey]*pendingAsk
}

func (a *application) askUser(ctx context.Context, question string, options []string) (string, []string, error) {
	scope := runScope(ctx)
	binding := tools.ScopeFromContext(ctx)
	if a.matrix == nil || !scope.matrix || binding.Unattended || cron.InCronContext(ctx) || scope.requester == "" {
		return "", nil, policy.ErrorEnvelope{Category: policy.PermissionDenied, Message: "User input is unavailable in a non-interactive run."}
	}
	key := askKey{binding.RoomID, binding.ThreadID, binding.SessionID, scope.requester}
	pending := &pendingAsk{answer: make(chan matrix.TurnInput, 1), scope: scope, ctx: ctx}
	a.asks.mu.Lock()
	if a.asks.pending[key] != nil {
		a.asks.mu.Unlock()
		return "", nil, errors.New("a question is already pending for this requester")
	}
	if a.asks.pending == nil {
		a.asks.pending = make(map[askKey]*pendingAsk)
	}
	a.asks.pending[key] = pending
	a.asks.mu.Unlock()
	defer func() {
		a.asks.mu.Lock()
		delete(a.asks.pending, key)
		a.asks.mu.Unlock()
	}()
	cleanOptions := slices.Clone(options)
	for i, option := range cleanOptions {
		cleanOptions[i] = a.secrets.scrub(option)
	}
	if _, err := a.matrix.SendFormatted(ctx, key.room, key.thread, scope.replyTo, uuid.NewString(),
		matrix.FormatAskUser(a.secrets.scrub(question), cleanOptions)); err != nil {
		return "", nil, err
	}
	select {
	case <-ctx.Done():
		return "", nil, ctx.Err()
	case answer := <-pending.answer:
		refs := make([]string, 0, len(answer.Attachments))
		for _, file := range answer.Attachments {
			refs = append(refs, file.Ref)
		}
		if answer.ReplySender != "" {
			quote := runtime.RoomContextEntry{SenderID: answer.ReplySender, Body: answer.ReplyBody}
			return runtime.BuildUserTurnEnvelope(answer.Text, runtime.TurnContext{Reply: &quote}, 0), refs, nil
		}
		return answer.Text, refs, nil
	}
}

func (cb matrixCallbacks) HasPending(room, thread, session, sender string) bool {
	cb.asks.mu.Lock()
	defer cb.asks.mu.Unlock()
	p := cb.asks.pending[askKey{room, thread, session, sender}]
	return p != nil && !p.delivered && p.ctx.Err() == nil
}

func (cb matrixCallbacks) DeliverAnswer(ctx context.Context, room, thread, session, sender string, input matrix.TurnInput) (bool, string) {
	cb.asks.mu.Lock()
	defer cb.asks.mu.Unlock()
	p := cb.asks.pending[askKey{room, thread, session, sender}]
	if p == nil || p.delivered || p.ctx.Err() != nil || ctx.Err() != nil {
		return false, ""
	}
	p.scope.mu.Lock()
	for _, file := range input.Attachments {
		cb.db.Pin(file.Ref)
		p.scope.pins = append(p.scope.pins, file.Ref)
	}
	p.scope.mu.Unlock()
	p.delivered = true
	p.answer <- input
	return true, ""
}

func (a *application) sendFile(ctx context.Context, file tools.SendFileRequest) (string, error) {
	scope := runScope(ctx)
	if scope.matrix && a.matrix != nil {
		binding := tools.ScopeFromContext(ctx)
		return a.matrix.SendFile(ctx, binding.RoomID, binding.ThreadID, scope.replyTo, file.Filename,
			file.MIMEType, file.Reader, file.Size, a.secrets.scrub(file.Caption))
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	scope.files = append(scope.files, fileDescriptor{file.Path, file.MIMEType, file.Size, a.secrets.scrub(file.Caption)})
	return "File sent to the current run output.", nil
}

func (a *application) notify(ctx context.Context, message string) error {
	scope := runScope(ctx)
	message = a.secrets.scrub(message)
	if scope.matrix && a.matrix != nil {
		_, err := a.matrix.SendFormatted(ctx, scope.dispatch.RoomID, scope.dispatch.ThreadID, scope.replyTo, uuid.NewString(),
			matrix.FormattedMessage{Body: message, HTML: matrix.MarkdownToHTML(message)})
		return err
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	scope.notifications = append(scope.notifications, message)
	return nil
}

func (a *application) unpin(scope *executionScope) {
	scope.mu.Lock()
	defer scope.mu.Unlock()
	for _, ref := range scope.pins {
		a.db.Unpin(ref)
	}
}

func (cb matrixCallbacks) SubmitTurn(ctx context.Context, input matrix.TurnInput) (matrix.TurnOutput, error) {
	return cb.turn(ctx, input, false)
}

func (cb matrixCallbacks) RetrySession(ctx context.Context, input matrix.TurnInput, modifier string) (matrix.TurnOutput, error) {
	input.Text = modifier
	return cb.turn(ctx, input, true)
}

func roomContextEntries(events []store.RoomLogEvent, before int64) []runtime.RoomContextEntry {
	entries := make([]runtime.RoomContextEntry, 0, len(events))
	for _, event := range slices.Backward(events) {
		if (before > 0 && event.IngestSeq >= before) || event.Redacted {
			continue
		}
		entries = append(entries, runtime.RoomContextEntry{Timestamp: time.UnixMilli(event.OriginTS).Format(time.RFC3339),
			SenderID: event.SenderID, SenderName: event.SenderName, TrustRole: event.TrustRole, Body: event.Body})
	}
	return entries
}

func (cb matrixCallbacks) turn(ctx context.Context, input matrix.TurnInput, retry bool) (matrix.TurnOutput, error) {
	ctx, done, err := cb.requestContext(ctx)
	if err != nil {
		return matrix.TurnOutput{}, err
	}
	defer done()
	s, release, err := cb.lease()
	if err != nil {
		return matrix.TurnOutput{}, err
	}
	defer release()
	req := policy.DispatchRequest{RoomID: input.RoomID, ThreadID: input.ThreadID, SessionID: input.SessionID,
		RunID: uuid.NewString(), ApproverID: input.SenderID}
	users := s.cfg.Matrix.ApproverUsers
	if !slices.Contains(users, req.ApproverID) {
		req.ApproverID = ""
	}
	scope := &executionScope{dispatch: req, requester: input.SenderID, replyTo: input.EventID, matrix: true, attachments: input.Attachments}
	ctx = withRunScope(ctx, scope)
	defer cb.unpin(scope)
	admin := slices.Contains(s.cfg.Matrix.AdminUsers, input.SenderID)
	ctx = cron.WithScope(ctx, cron.Scope{RoomID: input.RoomID, ThreadID: input.ThreadID, SessionID: input.SessionID, OwnerID: input.SenderID, Admin: admin})

	var text string
	switch {
	case input.Workflow != "":
		text, err = cb.runWorkflow(ctx, s, input.Workflow, input.Args)
	default:
		contextData := runtime.TurnContext{TriggerUser: input.SenderID}
		if input.Skill != "" {
			input.Text = strings.TrimSpace(input.Args + "\n" + input.Text)
		}
		sess, found, lookupErr := cb.db.FindSession(ctx, input.SessionID)
		if lookupErr != nil {
			cb.report("Matrix session lookup", lookupErr)
			return matrix.TurnOutput{}, &matrix.RequestError{Category: policy.Internal, Message: "Could not verify the session history boundary."}
		}
		if !found || sess.RoomID != input.RoomID || sess.ThreadID != input.ThreadID {
			return matrix.TurnOutput{}, cb.requestError(store.ErrNotFound)
		}
		if input.ReplyToEventID != "" {
			if input.ReplySender != "" {
				contextData.Reply = &runtime.RoomContextEntry{SenderID: input.ReplySender, Body: input.ReplyBody}
			} else {
				contextData.MissingContext = append(contextData.MissingContext, "replied-to message")
			}
		}
		if input.ThreadID != "" && cb.matrix != nil && input.ThreadID != input.ReplyToEventID {
			root, rootErr := cb.matrix.FetchThreadRoot(ctx, input.RoomID, input.ThreadID)
			if rootErr != nil {
				cb.log.Warn("Matrix thread root unavailable", "error", rootErr)
				contextData.MissingContext = append(contextData.MissingContext, "thread root")
			} else {
				contextData.ThreadRootSummary = root
			}
		}
		events, queryErr := cb.db.SearchRoomLog(ctx, store.RoomLogQuery{
			RoomID: input.RoomID, ThreadID: input.ThreadID, AfterSeq: sess.ClearedAfterIngestSeq, BeforeSeq: input.IngestSeq, Limit: 20,
		})
		if queryErr != nil {
			cb.log.Warn("Matrix room history unavailable", "error", queryErr)
			contextData.MissingContext = append(contextData.MissingContext, "recent room messages")
		} else {
			if contextData.Reply != nil {
				events = slices.DeleteFunc(events, func(e store.RoomLogEvent) bool { return e.EventID == input.ReplyToEventID })
			}
			contextData.RoomLog = roomContextEntries(events, input.IngestSeq)
		}
		out, runErr := s.runtime.RunTurn(ctx, runtime.TurnRequest{SessionID: input.SessionID, EventID: input.EventID,
			Text: input.Text, Context: contextData, Attachments: input.Attachments, ApproverID: req.ApproverID,
			RequesterID: input.SenderID, Skill: input.Skill, Retry: retry, Admin: admin, Progress: progressCallbacks(input.Progress, cb.secrets.scrub)})
		text, err = out.Text, runErr
	}
	if err != nil {
		cb.report("matrix turn", err)
		err = cb.requestError(err)
	}
	return matrix.TurnOutput{Text: cb.secrets.scrub(text)}, err
}

func (cb matrixCallbacks) requestError(err error) error {
	if err == nil {
		return nil
	}
	detail := runtime.RunFailure(err)
	var api *ctl.APIError
	if errors.As(err, &api) {
		detail.Category, detail.Message, detail.Retryable = api.Code, api.Message, api.Retryable
	}
	return &matrix.RequestError{Category: detail.Category, Message: cb.secrets.scrub(detail.Message), Retryable: detail.Retryable}
}

func progressCallbacks(send func(matrix.ProgressEvent), scrub func(string) string) runtime.ProgressCallbacks {
	if send == nil {
		return runtime.ProgressCallbacks{}
	}
	convert := func(kind matrix.ProgressEventKind) func(runtime.ProgressEvent) {
		return func(event runtime.ProgressEvent) {
			progress := matrix.ProgressEvent{Kind: kind, ID: event.ID, Label: scrub(event.Label), Detail: scrub(event.Detail), Status: scrub(event.Status), Restored: event.Restored, At: event.At}
			for _, todo := range event.Todos {
				progress.Todos = append(progress.Todos, matrix.TodoItem{Task: scrub(todo.Task), Status: scrub(todo.Status)})
			}
			send(progress)
		}
	}
	return runtime.ProgressCallbacks{OnPhase: convert(matrix.ProgressPhase), OnToolStart: convert(matrix.ProgressToolStart),
		OnToolEnd: convert(matrix.ProgressToolEnd), OnPlanUpdated: convert(matrix.ProgressPlanUpdated),
		OnWaiting: convert(matrix.ProgressWaiting), OnDone: convert(matrix.ProgressDone)}
}

func (cb matrixCallbacks) StatusMetrics(ctx context.Context) matrix.StatusMetrics {
	var metrics matrix.StatusMetrics
	if recent := cb.lastError.Load(); recent != nil {
		metrics.RecentErrorAt = recent.At
	}
	s, release, err := cb.lease()
	if err != nil {
		return metrics
	}
	defer release()
	usage := cb.llmStatus(s)
	metrics.Available = true
	metrics.CacheHitRatio, metrics.LastPromptTokens = usage.CacheHitRatio, usage.LastPromptTokens
	metrics.ActiveRuns = s.runtime.ActiveCount()
	disk, err := cb.storageStatus(ctx, s)
	if err == nil {
		metrics.StorageAvailable = true
		metrics.DiskBytes = disk.DBBytes + disk.MemoryBytes + disk.StagedBytes
		metrics.StagedBytes = disk.StagedBytes
	}
	return metrics
}

func (cb matrixCallbacks) StopSession(id string) bool {
	cb.approvals.RevokeForSession(id)
	cb.stateMu.Lock()
	defer cb.stateMu.Unlock()
	s := cb.active.Load()
	stopped := s != nil && s.runtime.Stop(id)
	for retired := range cb.retiring {
		stopped = retired.runtime.Stop(id) || stopped
	}
	return stopped
}

func (cb matrixCallbacks) SummarizeSession(ctx context.Context, id string) (string, error) {
	ctx, done, err := cb.requestContext(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	s, release, err := cb.lease()
	if err != nil {
		return "", err
	}
	defer release()
	text, err := s.runtime.SummarizeNow(ctx, id)
	return cb.secrets.scrub(text), cb.requestError(err)
}

func (cb matrixCallbacks) UndoSession(ctx context.Context, id string) (int, error) {
	cb.approvals.RevokeForSession(id)
	count, err := cb.active.Load().runtime.UndoLastTurn(ctx, id)
	return count, cb.requestError(err)
}

func (cb matrixCallbacks) ListCredentials() []string {
	cb.credMu.Lock()
	defer cb.credMu.Unlock()
	if cb.vault == nil {
		return nil
	}
	return cb.vault.List()
}

func (cb matrixCallbacks) Reload(ctx context.Context) matrix.ReloadView {
	value, err := (controlHandler{cb.application}).Reload(ctx, ctl.ReloadRequest{})
	if err != nil {
		view := matrix.ReloadView{ErrorMessage: err.Error(), ConfigVersion: int(cb.active.Load().version)}
		var api *ctl.APIError
		if errors.As(err, &api) && api.Details != nil {
			view.ErrorMessage = fmt.Sprint(api.Details["reason"])
			view.ErrorFile = fmt.Sprint(api.Details["file"])
			switch line := api.Details["line"].(type) {
			case int:
				view.ErrorLine = line
			case int32:
				view.ErrorLine = int(line)
			}
		}
		return view
	}
	res := value.(ReloadResult)
	return matrix.ReloadView{Success: res.OK, PreviousVersion: int(res.PreviousVersion), ConfigVersion: int(res.ConfigVersion),
		RestartRequired: res.RestartRequired, RestartFields: res.RestartFields, RevokedApprovals: res.RevokedApprovals}
}

func (cb matrixCallbacks) SkillAndWorkflowNames() ([]string, []string) {
	ext := cb.active.Load().ext
	return slices.Sorted(maps.Keys(ext.Skills)), slices.Sorted(maps.Keys(ext.Workflows))
}

func (a *application) runWorkflow(ctx context.Context, s *snapshot, name, args string) (string, error) {
	name = workflowName(name)
	source, ok := s.workflowSources[name]
	if !ok || strings.ContainsAny(name, "/\\") {
		return "", apiError(404, "not_found", "Workflow not found in the active configuration.", false)
	}
	return a.executeWorkflow(ctx, s, name+".star", source, args)
}

func (a *application) runLocalWorkflow(ctx context.Context, s *snapshot, name, source, args string) (string, error) {
	if len(source) > 512<<10 || name == "" || strings.ContainsAny(name, "/\\") {
		return "", apiError(400, "invalid_argument", "Invalid local workflow name or size.", false)
	}
	if findings := workflow.CheckSource(name, []byte(source), KnownTools()); len(findings) > 0 {
		return "", apiError(400, "invalid_argument", a.secrets.scrub(findings[0].Error()), false)
	}
	return a.executeWorkflow(ctx, s, name, []byte(source), args)
}

func (a *application) executeWorkflow(ctx context.Context, s *snapshot, name string, source []byte, args string) (string, error) {
	scope := runScope(ctx)
	handle, claimed := s.runtime.Claim(ctx, scope.dispatch.SessionID)
	if !claimed {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", runtime.ErrSessionBusy
	}
	defer handle.Close()
	handle.TryFinish()
	ctx = handle.Context()
	input := args
	refs := make([]string, 0, len(scope.attachments))
	for _, file := range scope.attachments {
		refs = append(refs, file.Ref)
		input += "\nattachment:" + file.Ref
	}
	save := func(ctx context.Context, role, kind, text string, eventID string, refs []string) error {
		payload, err := json.Marshal(llm.Message{Role: role, Content: a.secrets.scrub(text)})
		if err != nil {
			return err
		}
		_, err = a.db.AppendMessage(ctx, store.Message{SessionID: scope.dispatch.SessionID, TurnID: scope.dispatch.RunID, Role: role,
			Kind: kind, PayloadJSON: string(payload), EventID: eventID, Refs: refs})
		return err
	}
	if err := save(ctx, "user", "resource", "Workflow "+name+"\n"+input, scope.replyTo, refs); err != nil {
		return "", err
	}
	text, err := s.workflowEng.RunSource(ctx, name, source, input, workflowLimits(s.cfg))
	terminal := text
	if err != nil {
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			terminal = "Workflow canceled."
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			terminal = "Workflow timed out."
		default:
			failure := runtime.RunFailure(err)
			terminal = fmt.Sprintf("Workflow failed. %s (category=%s, retryable=%t)", failure.Message, failure.Category, failure.Retryable)
		}
	}
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return text, errors.Join(err, save(final, "assistant", "assistant", terminal, "", nil))
}
