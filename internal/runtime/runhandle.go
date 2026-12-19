package runtime

import (
	"context"
	"slices"
	"sync"

	"ageage/internal/store"
)

// SteeringInput is a follow-up message with any attachments already staged.
type SteeringInput struct {
	Text, EventID string
	Attachments   []store.StagedFile
}

// RunHandle owns the ordered inbox and cancellation for one active session run.
type RunHandle struct {
	registry  *runRegistry
	sessionID string
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}

	mu     sync.Mutex
	queue  []*inboxEntry
	sealed bool
	closed bool
}

type inboxEntry struct {
	ready chan struct{}
	input SteeringInput
	ok    bool
}

type runRegistry struct {
	sync.Mutex
	bySession map[string]*RunHandle
}

var standaloneRuns runRegistry

func Claim(ctx context.Context, sessionID string) (*RunHandle, bool) {
	return standaloneRuns.claim(ctx, sessionID)
}
func Stop(sessionID string) bool { return standaloneRuns.stop(sessionID) }
func ActiveCount() int           { return standaloneRuns.count() }
func (e *Engine) Claim(ctx context.Context, sessionID string) (*RunHandle, bool) {
	return e.runs.claim(ctx, sessionID)
}

// claim returns the existing run if the session already has an owner.
func (r *runRegistry) claim(ctx context.Context, sessionID string) (*RunHandle, bool) {
	r.Lock()
	defer r.Unlock()
	if h := r.bySession[sessionID]; h != nil {
		return h, false
	}
	if sessionID == "" || ctx.Err() != nil {
		return nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	if r.bySession == nil {
		r.bySession = make(map[string]*RunHandle)
	}
	h := &RunHandle{registry: r, sessionID: sessionID, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	r.bySession[sessionID] = h
	return h, true
}

func (h *RunHandle) Context() context.Context { return h.ctx }
func (h *RunHandle) Done() <-chan struct{}    { return h.done }

// Prepare reserves an inbox slot before running the caller's staging function.
func (h *RunHandle) Prepare(fn func(context.Context) SteeringInput) bool {
	h.mu.Lock()
	if fn == nil || h.sealed || h.ctx.Err() != nil {
		h.mu.Unlock()
		return false
	}
	entry := &inboxEntry{ready: make(chan struct{})}
	h.queue = append(h.queue, entry)
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !entry.ok {
			if i := slices.Index(h.queue, entry); i >= 0 {
				h.queue = slices.Delete(h.queue, i, i+1)
			}
		}
		close(entry.ready)
	}()
	input := fn(h.ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return false
	}
	input.Attachments = slices.Clone(input.Attachments)
	entry.input, entry.ok = input, true
	return true
}

// Drain consumes the current reservations in order. The run owner calls Drain.
func (h *RunHandle) Drain(ctx context.Context) []SteeringInput {
	h.mu.Lock()
	entries := slices.Clone(h.queue)
	h.mu.Unlock()

	var inputs []SteeringInput
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return inputs
		case <-h.ctx.Done():
			return inputs
		case <-entry.ready:
		}
		h.mu.Lock()
		if ctx.Err() != nil || h.ctx.Err() != nil {
			h.mu.Unlock()
			return inputs
		}
		if i := slices.Index(h.queue, entry); i >= 0 {
			h.queue = slices.Delete(h.queue, i, i+1)
			if entry.ok {
				inputs = append(inputs, entry.input)
			}
		}
		h.mu.Unlock()
	}
	return inputs
}

func (h *RunHandle) pending() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.queue) > 0
}

func (h *RunHandle) preparing() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, entry := range h.queue {
		select {
		case <-entry.ready:
		default:
			return true
		}
	}
	return false
}

// TryFinish seals admission if there are no outstanding reservations.
func (h *RunHandle) TryFinish() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.queue) > 0 {
		return false
	}
	h.sealed = true
	return true
}

func (h *RunHandle) Cancel() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cancel()
	h.sealed = true
	h.queue = nil
}

// Close releases the session only after its owner has finished writing history.
func (h *RunHandle) Close() {
	h.Cancel()
	r := h.registry
	r.Lock()
	defer r.Unlock()
	if !h.closed {
		h.closed = true
		delete(r.bySession, h.sessionID)
		close(h.done)
	}
}

func (r *runRegistry) stop(sessionID string) bool {
	r.Lock()
	h := r.bySession[sessionID]
	r.Unlock()
	if h == nil {
		return false
	}
	h.Cancel()
	return true
}

func (r *runRegistry) count() int {
	r.Lock()
	defer r.Unlock()
	return len(r.bySession)
}
