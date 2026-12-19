package app

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"time"

	"ageage/internal/matrix"
)

type StatusResult struct {
	Instance      string        `json:"instance"`
	Version       string        `json:"version"`
	PID           int           `json:"pid"`
	StartedAt     time.Time     `json:"started_at"`
	UptimeSeconds int64         `json:"uptime_seconds"`
	Draining      bool          `json:"draining"`
	Config        ConfigStatus  `json:"config"`
	LLM           LLMStatus     `json:"llm"`
	Matrix        MatrixStatus  `json:"matrix"`
	Runtime       RuntimeStatus `json:"runtime"`
	Storage       StorageStatus `json:"storage"`
	Tools         ToolsStatus   `json:"tools"`
	MCP           []MCPStatus   `json:"mcp"`
	Cron          CronStatus    `json:"cron"`
	RecentError   *recentError  `json:"recent_error"`
	LastError     *recentError  `json:"last_error"`
}

type ConfigStatus struct {
	Version         uint64    `json:"version"`
	LoadedAt        time.Time `json:"loaded_at"`
	Path            string    `json:"path"`
	RestartRequired bool      `json:"restart_required"`
	RestartFields   []string  `json:"restart_fields"`
}

type LLMStatus struct {
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	ContextWindow    int     `json:"context_window"`
	LastPromptTokens int     `json:"last_prompt_tokens"`
	CacheHitRatio    float64 `json:"cache_hit_ratio"`
}

type MatrixStatus struct {
	Enabled               bool       `json:"enabled"`
	Connected             bool       `json:"connected"`
	UserID                string     `json:"user_id"`
	LastSyncAt            *time.Time `json:"last_sync_at"`
	NextBatchPresent      bool       `json:"next_batch_present"`
	EncryptedRoomsBlocked []string   `json:"encrypted_rooms_blocked"`
}

type RuntimeStatus struct {
	ActiveRuns       int      `json:"active_runs"`
	PendingApprovals int      `json:"pending_approvals"`
	PendingEvents    int      `json:"pending_events"`
	BacklogEvents    int      `json:"backlog_events"`
	ActivePacks      []string `json:"active_packs"`
}

type StorageStatus struct {
	DBBytes          int64 `json:"db_bytes"`
	StagedBytes      int64 `json:"staged_bytes"`
	StagedFiles      int   `json:"staged_files"`
	StagedQuotaBytes int64 `json:"staged_quota_bytes"`
	MemoryBytes      int64 `json:"memory_md_bytes"`
}

type ToolsStatus struct {
	Always   []string `json:"always"`
	OnDemand []string `json:"on_demand"`
}

type MCPStatus struct {
	Server    string `json:"server"`
	State     string `json:"state"`
	LastError string `json:"last_error"`
}

type CronStatus struct {
	EnabledJobs int        `json:"enabled_jobs"`
	PausedJobs  int        `json:"paused_jobs"`
	RunningRuns int        `json:"running_runs"`
	NextRunAt   *time.Time `json:"next_run_at"`
}

func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

func (h controlHandler) Status(ctx context.Context) (any, error) {
	ctx, done, err := h.requestContext(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	s, release, err := h.lease()
	if err != nil {
		return nil, err
	}
	defer release()
	ratio, _ := s.usage.CacheHitRatio()
	status := StatusResult{Instance: h.paths.Instance, Version: Version, PID: os.Getpid(), StartedAt: h.started,
		UptimeSeconds: int64(time.Since(h.started).Seconds()), Draining: h.draining.Load(),
		Config: ConfigStatus{s.version, s.loadedAt, h.paths.ConfigFile(), s.restartRequired, s.restartFields},
		LLM: LLMStatus{s.cfg.LLM.Provider, h.secrets.scrub(s.cfg.LLM.Model), positive(s.cfg.LLM.ContextWindow, 131072),
			s.usage.LastPromptTokens(), ratio},
		Matrix:  MatrixStatus{Enabled: h.matrix != nil, UserID: h.secrets.scrub(h.matrixIdentity.UserID), EncryptedRoomsBlocked: []string{}},
		Runtime: RuntimeStatus{ActiveRuns: s.runtime.ActiveCount(), PendingApprovals: h.approvals.PendingCount()},
		Storage: StorageStatus{DBBytes: fileSize(h.paths.DBFile()) + fileSize(h.paths.DBFile()+"-wal"),
			StagedQuotaBytes: s.cfg.Storage.StagedMaxBytes, MemoryBytes: fileSize(h.paths.MemoryFile())},
		Tools: ToolsStatus{Always: append([]string{}, s.cfg.Tools.Always...), OnDemand: append([]string{}, s.cfg.Tools.OnDemand...)},
		MCP:   []MCPStatus{}, Cron: CronStatus{RunningRuns: h.scheduler.RunningCount()},
	}
	if recent := h.lastError.Load(); recent != nil {
		copy := *recent
		copy.Message = h.secrets.scrub(copy.Message)
		status.RecentError, status.LastError = &copy, &copy
	}
	status.Storage.StagedFiles, status.Storage.StagedBytes, err = h.db.StagedUsage(ctx)
	if err != nil {
		return nil, h.operationError("status", err)
	}
	if h.matrix != nil {
		live := h.matrix.SyncStatus()
		status.Matrix.Connected, status.Matrix.NextBatchPresent = live.Connected, live.NextBatchPresent
		if !live.LastSyncAt.IsZero() {
			status.Matrix.LastSyncAt = &live.LastSyncAt
		}
		status.Matrix.EncryptedRoomsBlocked = append(status.Matrix.EncryptedRoomsBlocked, h.matrix.EncryptedRoomsBlocked()...)
		status.Runtime.PendingEvents, status.Runtime.BacklogEvents = live.PendingEvents, live.BacklogEvents
	}
	allowedPacks := make(map[string]bool)
	for _, entry := range s.packs.BuildPackIndex() {
		if entry.Kind == "pack" {
			allowedPacks[entry.Name] = true
		}
	}
	packs := append([]string{}, s.cfg.Tools.Always...)
	opened, err := h.db.ActiveSessionPacks(ctx)
	if err != nil {
		return nil, h.operationError("status", err)
	}
	for _, jsonPacks := range opened {
		var names []string
		if json.Unmarshal([]byte(jsonPacks), &names) == nil {
			for _, name := range names {
				if allowedPacks[name] {
					packs = append(packs, name)
				}
			}
		}
	}
	slices.Sort(packs)
	status.Runtime.ActivePacks = slices.Compact(packs)
	for _, health := range s.mcpMgr.Health() {
		status.MCP = append(status.MCP, MCPStatus{health.Server, health.State, h.secrets.scrub(health.LastError)})
		status.Tools.OnDemand = append(status.Tools.OnDemand, health.Server)
	}
	jobs, err := h.db.ListJobs(ctx)
	if err != nil {
		return nil, h.operationError("status", err)
	}
	for _, job := range jobs {
		if !job.Enabled {
			status.Cron.PausedJobs++
		} else {
			status.Cron.EnabledJobs++
			if next := millisecondTime(job.NextRunAt); next != nil && (status.Cron.NextRunAt == nil || next.Before(*status.Cron.NextRunAt)) {
				status.Cron.NextRunAt = next
			}
		}
	}
	return status, nil
}

func (cb matrixCallbacks) Status(ctx context.Context) matrix.StatusView {
	value, err := (controlHandler{cb.application}).Status(ctx)
	if err != nil {
		return matrix.StatusView{RecentError: cb.secrets.scrub(err.Error())}
	}
	status := value.(StatusResult)
	view := matrix.StatusView{Model: status.LLM.Model, ConfigVersion: int(status.Config.Version),
		RestartRequired: status.Config.RestartRequired, PendingEvents: status.Runtime.PendingEvents,
		BacklogEvents: status.Runtime.BacklogEvents, CacheHitRatio: status.LLM.CacheHitRatio,
		LastPromptTokens: status.LLM.LastPromptTokens, DBBytes: status.Storage.DBBytes, StagedBytes: status.Storage.StagedBytes,
		StagedQuotaBytes: status.Storage.StagedQuotaBytes, ActivePacks: status.Runtime.ActivePacks}
	if status.RecentError != nil {
		view.RecentError = status.RecentError.Message
	}
	for _, entry := range status.MCP {
		view.MCPHealth = append(view.MCPHealth, matrix.MCPHealthView{Server: entry.Server, State: entry.State, LastError: entry.LastError})
	}
	return view
}
