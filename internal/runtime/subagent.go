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

	"github.com/google/uuid"
)

type SubAgentRequest struct {
	SessionID, Task, TaskContext string
	ParentTools                  []string
	// Nil inherits the parent's available tools. A non-nil list restricts them to its intersection,
	// and an empty list allows none.
	AllowedTools         []string
	Depth, MaxIterations int
	Timeout              time.Duration
	ApproverID           string
	Unattended, Cron     bool
	Progress             ProgressCallbacks
}

type runBudget struct {
	mu               sync.Mutex
	tokens, reserved int
	usage            llm.UsageTracker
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
		req.Progress.OnPlanUpdated = nil
	} else {
		if depth > e.maxDepth {
			return "", ErrDelegateDepth
		}
		if req.SessionID == "" {
			return "", errors.New("session ID is required")
		}
		handle, claimed := e.Claim(ctx, req.SessionID)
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
		isCron := req.Cron || policy.InScheduledRun(ctx)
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
		run.progressMu = caller.run.progressMu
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
