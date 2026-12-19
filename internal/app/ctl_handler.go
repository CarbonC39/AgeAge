package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"ageage/internal/config"
	"ageage/internal/creds"
	"ageage/internal/cron"
	"ageage/internal/ctl"
	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/runtime"
	"ageage/internal/store"

	"github.com/google/uuid"
)

type controlHandler struct{ *application }

var _ ctl.Handler = controlHandler{}

const cliRoom = "cli"

func apiError(status int, code, message string, retryable bool) *ctl.APIError {
	return &ctl.APIError{Status: status, Code: code, Message: message, Retryable: retryable}
}

func (h controlHandler) operationError(component string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var api *ctl.APIError
	if errors.As(err, &api) {
		return api
	}
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return apiError(404, "not_found", "Record not found.", false)
	}
	value := runtime.RunFailure(err)
	status, code := http.StatusInternalServerError, value.Category
	switch value.Category {
	case policy.InvalidArgs:
		status, code = 400, "invalid_argument"
	case policy.NotFound:
		status = 404
	case policy.Conflict:
		status = 409
	case policy.PermissionDenied, policy.ApprovalDenied, policy.NetworkBlocked:
		status, code = 403, "permission_denied"
	case policy.RateLimited:
		status = 429
	case policy.Timeout, policy.ApprovalTimeout:
		status = 504
	case "upstream_error":
		status = 502
	case "limit_exceeded":
		status = 422
	}
	if status >= 500 || status == 429 {
		h.report(component, err)
	}
	message := h.secrets.scrub(value.Message)
	if value.Category == policy.Internal {
		message = "The " + component + " operation failed. " + message
	}
	return apiError(status, code, message, value.Retryable)
}

type RunResult struct {
	RunID         string           `json:"run_id"`
	TurnID        string           `json:"turn_id"`
	SessionID     string           `json:"session_id"`
	Status        string           `json:"status"`
	Reply         string           `json:"reply"`
	Text          string           `json:"text"`
	OutboundFiles []fileDescriptor `json:"outbound_files"`
	Files         []fileDescriptor `json:"files"`
	Notifications []string         `json:"notifications,omitempty"`
	Usage         runUsage         `json:"usage"`
	StopReason    string           `json:"stop_reason"`
	Error         *ctl.APIError    `json:"error,omitempty"`
}

type runUsage struct {
	Iterations       int   `json:"iterations"`
	PromptTokens     int   `json:"prompt_tokens"`
	CachedTokens     int   `json:"cached_prompt_tokens"`
	CompletionTokens int   `json:"completion_tokens"`
	TotalTokens      int   `json:"total_tokens"`
	DurationMS       int64 `json:"duration_ms"`
}

func usageFor(iterations int, usage llm.Usage, started time.Time) runUsage {
	return runUsage{iterations, usage.PromptTokens, usage.CachedPromptTokens, usage.CompletionTokens,
		usage.TotalTokens, time.Since(started).Milliseconds()}
}

func (h controlHandler) Run(ctx context.Context, req ctl.RunRequest) (any, error) {
	ctx, done, err := h.requestContext(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return nil, apiError(429, "busy", "The concurrent run limit has been reached.", true)
	}
	started := time.Now()
	s, release, err := h.lease()
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, seconds(positive(s.cfg.Limits.RunTimeoutSec, 300)))
	defer cancel()
	room := req.RoomID
	if room == "" {
		room = cliRoom
	} else if !matrixRoomID.MatchString(room) {
		return nil, apiError(400, "invalid_argument", "Invalid Matrix room ID.", false)
	}
	var session store.Session
	if req.SessionID == "" {
		session, err = h.db.CreateSession(ctx, room, req.ThreadID, req.DisplayName)
	} else {
		var found bool
		session, found, err = h.db.FindSession(ctx, req.SessionID)
		if err == nil && !found {
			err = store.ErrNotFound
		}
		if err == nil && ((req.RoomID != "" && room != session.RoomID) || (req.ThreadID != "" && req.ThreadID != session.ThreadID)) {
			return nil, apiError(400, "invalid_argument", "The session does not match the requested room or thread.", false)
		}
	}
	if err != nil {
		return nil, h.operationError("session", err)
	}
	scope := &executionScope{dispatch: policy.DispatchRequest{RoomID: session.RoomID, ThreadID: session.ThreadID,
		SessionID: session.ID, RunID: uuid.NewString(), Unattended: true},
		files: []fileDescriptor{}}
	defer h.unpin(scope)
	ctx = withRunScope(ctx, scope)
	ctx = cron.WithScope(ctx, cron.Scope{RoomID: session.RoomID, ThreadID: session.ThreadID, SessionID: session.ID, OwnerID: "cli", Admin: true})
	attachments, err := h.stageAttachments(ctx, s, scope, req.Attachments)
	if err != nil {
		return nil, err
	}
	var result runtime.TurnResult
	if req.WorkflowSource != nil && req.Workflow == "" {
		return nil, apiError(400, "invalid_argument", "A workflow name is required with local workflow source.", false)
	}
	if req.Workflow != "" {
		result.TurnID = scope.dispatch.RunID
		scope.attachments = attachments
		if req.WorkflowSource != nil {
			result.Text, err = h.runLocalWorkflow(ctx, s, req.Workflow, *req.WorkflowSource, req.Args)
		} else {
			result.Text, err = h.runWorkflow(ctx, s, req.Workflow, req.Args)
		}
		result.Usage = scope.usage.Snapshot()
	} else {
		iterations := 0
		if req.MaxIterations != nil {
			iterations = *req.MaxIterations
		}
		result, err = s.runtime.RunTurn(ctx, runtime.TurnRequest{SessionID: session.ID, Text: req.Prompt,
			Attachments: attachments, Unattended: true, RequesterID: "cli", Admin: true, MaxIterations: iterations})
	}
	var failure *ctl.APIError
	status, reason := "succeeded", "end_turn"
	if err != nil {
		switch {
		case errors.Is(err, runtime.ErrRefusal):
			status, reason = "failed", "refusal"
		case errors.Is(err, runtime.ErrTruncated):
			status, reason = "failed", "output_limit"
		case errors.Is(err, runtime.ErrIterations):
			status, reason = "failed", "iteration_limit"
		case errors.Is(err, runtime.ErrRunTokens), errors.Is(err, runtime.ErrContextLimit):
			status, reason = "failed", "token_limit"
		case errors.Is(err, runtime.ErrRepeatedTool):
			status, reason = "failed", "repeated_tool_error"
		default:
			return nil, h.operationError("run", err)
		}
		detail := runtime.RunFailure(err)
		failure = &ctl.APIError{Code: reason, Message: h.secrets.scrub(detail.Message), Retryable: detail.Retryable}
	}
	text := h.secrets.scrub(result.Text)
	return RunResult{RunID: result.TurnID, TurnID: result.TurnID, SessionID: session.ID, Status: status,
		Reply: text, Text: text, Files: scope.files, OutboundFiles: scope.files, Notifications: scope.notifications,
		Usage: usageFor(result.Iterations, result.Usage, started), StopReason: reason, Error: failure}, nil
}

func (h controlHandler) stageAttachments(ctx context.Context, s *snapshot, scope *executionScope, attachments []ctl.RunAttachment) ([]store.StagedFile, error) {
	var files []store.StagedFile
	total := s.cfg.Multimodal.MaxTurnAttachmentBytes
	for _, attachment := range attachments {
		path, err := config.ExpandPath(attachment.Path, h.paths)
		if err != nil || !filepath.IsAbs(path) {
			return nil, apiError(400, "invalid_argument", "An attachment must have an absolute local path.", false)
		}
		file, actual, err := s.roots.OpenLocalAttachment(path)
		if err != nil {
			var classified *policy.ErrorEnvelope
			if errors.As(err, &classified) && classified.Category == policy.PermissionDenied {
				return nil, apiError(403, "permission_denied", "Protected or non-regular paths cannot be attached.", false)
			}
			return nil, apiError(400, "invalid_argument", "An attachment must be a readable regular file.", false)
		}
		limit := min(s.cfg.Multimodal.MaxAttachmentBytes, total)
		if limit <= 0 || actual.Size() > limit {
			file.Close()
			return nil, apiError(400, "invalid_argument", "Attachments exceed the configured size limit.", false)
		}
		mime := attachment.MIME
		if mime == "" {
			var prefix [512]byte
			n, readErr := file.ReadAt(prefix[:], 0)
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				file.Close()
				return nil, h.operationError("attachment MIME detection", readErr)
			}
			mime = http.DetectContentType(prefix[:n])
		}
		staged, err := h.db.StagePinned(ctx, scope.dispatch.SessionID, "upload", filepath.Base(path), mime, file, limit)
		file.Close()
		if err != nil {
			if errors.Is(err, store.ErrStagedTooLarge) || errors.Is(err, store.ErrStagedQuota) {
				return nil, apiError(400, "invalid_argument", "The attachment exceeds the staging limits.", false)
			}
			return nil, h.operationError("attachment staging", err)
		}
		files = append(files, staged)
		scope.pins = append(scope.pins, staged.Ref)
		total -= staged.Bytes
	}
	return files, nil
}

type GCResult struct {
	OK                bool      `json:"ok"`
	DryRun            bool      `json:"dry_run"`
	StartedAt         time.Time `json:"started_at"`
	DurationMS        int64     `json:"duration_ms"`
	DeletedFiles      int       `json:"deleted_files"`
	ReclaimedBytes    int64     `json:"reclaimed_bytes"`
	RecoveredPending  int       `json:"recovered_pending"`
	RecoveredDeleting int       `json:"recovered_deleting"`
	SkippedActiveRefs int       `json:"skipped_active_refs"`
	RoomLogPruned     int       `json:"room_log_pruned"`
	StagedBytesAfter  int64     `json:"staged_bytes_after"`
}

func RunGC(ctx context.Context, database *store.Store, cfg config.StorageConfig, req ctl.GCRequest) (GCResult, error) {
	age := time.Duration(cfg.StagedTTLDays) * 24 * time.Hour
	if req.MaxAge != "" {
		var err error
		age, err = time.ParseDuration(req.MaxAge)
		if err != nil || age <= 0 {
			return GCResult{}, apiError(400, "invalid_argument", "Maximum age must be a positive duration.", false)
		}
		req.ForceExpiredUploads = true
	}
	started := time.Now().UTC()
	stats, err := database.RunGC(ctx, store.GCOptions{MaxAge: age, MaxBytes: cfg.StagedMaxBytes,
		DryRun: req.DryRun, ForceExpiredUploads: req.ForceExpiredUploads, RoomLogLimit: cfg.RoomLogMaxPerRoom})
	return GCResult{err == nil, req.DryRun, started, time.Since(started).Milliseconds(),
		stats.FilesRemoved + stats.OrphansRemoved + stats.TempRemoved, stats.BytesRemoved,
		stats.RecoveredPending, stats.RecoveredDeleting, stats.SkippedActive, stats.RoomLogPruned, stats.StagedBytesAfter}, err
}

func (h controlHandler) GC(ctx context.Context, req ctl.GCRequest) (any, error) {
	ctx, done, err := h.requestContext(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if !h.gcMu.TryLock() {
		return nil, apiError(409, "conflict", "Garbage collection is already running.", true)
	}
	defer h.gcMu.Unlock()
	result, err := RunGC(ctx, h.db, h.active.Load().cfg.Storage, req)
	return result, h.operationError("garbage collection", err)
}

func (a *application) registerVaultSecrets() {
	if a.vault != nil {
		for _, name := range a.vault.List() {
			value, _ := a.vault.Get(name)
			a.secrets.add(value)
		}
	}
}

func (h controlHandler) credentialMetadata(name string) ctl.CredentialMetadata {
	meta, _ := h.vault.Metadata(name)
	scrub := func(values []string) []string {
		out := make([]string, 0, len(values))
		for _, value := range values {
			out = append(out, h.secrets.scrub(value))
		}
		return out
	}
	return ctl.CredentialMetadata{Name: h.secrets.scrub(name), Description: h.secrets.scrub(meta.Description),
		AllowedTools: scrub(meta.AllowedTools), AllowedHosts: scrub(meta.AllowedHosts), UpdatedAt: meta.UpdatedAt}
}

func (h controlHandler) ListCredentials(_ context.Context) ([]ctl.CredentialMetadata, error) {
	h.credMu.Lock()
	defer h.credMu.Unlock()
	result := []ctl.CredentialMetadata{}
	if h.vault != nil {
		for _, name := range h.vault.List() {
			result = append(result, h.credentialMetadata(name))
		}
	}
	return result, nil
}

func (h controlHandler) SetCredential(ctx context.Context, req ctl.CredentialRequest) (ctl.CredentialMetadata, bool, error) {
	h.credMu.Lock()
	defer h.credMu.Unlock()
	if err := ctx.Err(); err != nil {
		return ctl.CredentialMetadata{}, false, err
	}
	if h.vault == nil {
		vault, err := openVault(h.paths)
		if err != nil {
			return ctl.CredentialMetadata{}, false, h.operationError("credential vault", err)
		}
		if vault == nil {
			return ctl.CredentialMetadata{}, false, apiError(400, "invalid_argument", "A master key is required. Run ageage cred keygen.", false)
		}
		h.vault = vault
		h.registerVaultSecrets()
	}
	h.secrets.add(req.Value)
	_, existing := h.vault.Get(req.Name)
	err := h.vault.SetWithMetadata(req.Name, req.Value, creds.Metadata{Description: req.Description,
		AllowedTools: req.AllowedTools, AllowedHosts: req.AllowedHosts})
	if err != nil {
		return ctl.CredentialMetadata{}, false, h.operationError("credential vault", err)
	}
	return h.credentialMetadata(req.Name), !existing, nil
}

func (h controlHandler) DeleteCredential(ctx context.Context, name string) error {
	h.credMu.Lock()
	defer h.credMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.vault == nil {
		return h.operationError("credential vault", os.ErrNotExist)
	}
	return h.operationError("credential vault", h.vault.Remove(name))
}
