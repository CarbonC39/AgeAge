package matrix

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"fmt"
	"html"
	"maunium.net/go/mautrix"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ProgressMode selects how the Matrix progress card is rendered.
type ProgressMode string

const (
	ProgressModeDetails ProgressMode = "details"
	ProgressModeMinimal ProgressMode = "minimal"
	ProgressModeOff     ProgressMode = "off"
)

const (
	defaultCreateDelay  = 2 * time.Second
	defaultEditInterval = 1 * time.Second
	defaultMaxEntries   = 10
	progressMsgType     = "m.notice"
	maxDetailChars      = 120
)

// ProgressEventKind identifies the category of a progress update.
type ProgressEventKind string

const (
	ProgressPhase       ProgressEventKind = "Phase"
	ProgressToolStart   ProgressEventKind = "ToolStart"
	ProgressToolEnd     ProgressEventKind = "ToolEnd"
	ProgressPlanUpdated ProgressEventKind = "PlanUpdated"
	ProgressWaiting     ProgressEventKind = "Waiting"
	ProgressDone        ProgressEventKind = "Done"
)

// TodoItem represents one entry in the run's todo list.
type TodoItem struct {
	Task   string
	Status string // "pending" | "in_progress" | "done"
}

// ProgressEvent describes a single runtime progress update.
type ProgressEvent struct {
	Kind   ProgressEventKind
	Label  string
	Detail string
	Status string
	Todos  []TodoItem
	At     time.Time
}

// ProgressEntry stores one rendered log item in the collapsible card body.
type ProgressEntry struct {
	Label  string
	Detail string
	Status string
	At     time.Time
}

// SendFn creates a new Matrix message and returns its event ID.
type SendFn func(ctx context.Context, msgType string, msg FormattedMessage) (string, error)

// EditFn replaces an existing Matrix message in place.
type EditFn func(ctx context.Context, eventID, msgType string, msg FormattedMessage) error

// ProgressCardConfig configures a ProgressCard instance.
type ProgressCardConfig struct {
	Mode         ProgressMode
	CreateDelay  time.Duration
	EditInterval time.Duration
	MaxEntries   int
	SendFn       SendFn
	EditFn       EditFn
}

// ProgressCard manages a single throttled, serialized Matrix progress notice.
// Card creation is delayed until CreateDelay elapses so short runs never spam
// a card. Failures in SendFn or EditFn are swallowed so final reply delivery
// is never blocked or failed.
type ProgressCard struct {
	mode         ProgressMode
	createDelay  time.Duration
	editInterval time.Duration
	maxEntries   int
	sendFn       SendFn
	editFn       EditFn
	baseCtx      context.Context

	// opMu strictly serializes outbound SendFn and EditFn calls.
	opMu sync.Mutex

	mu          sync.Mutex
	started     bool
	done        bool
	eventID     string
	summary     string
	entries     []ProgressEntry
	overflow    int
	todos       []TodoItem
	dirty       bool
	nextAllowed time.Time
	lastFlush   time.Time
	createTimer *time.Timer
	editTimer   *time.Timer
}

// NewProgressCard constructs a new ProgressCard with safe defaults.
func NewProgressCard(ctx context.Context, cfg ProgressCardConfig) *ProgressCard {
	if ctx == nil {
		ctx = context.Background()
	}
	mode := cfg.Mode
	if mode == "" {
		mode = ProgressModeDetails
	}
	delay := cfg.CreateDelay
	if delay == 0 {
		delay = defaultCreateDelay
	}
	interval := cfg.EditInterval
	if interval == 0 {
		interval = defaultEditInterval
	}
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxEntries
	}
	return &ProgressCard{
		mode:         mode,
		createDelay:  delay,
		editInterval: interval,
		maxEntries:   maxEntries,
		sendFn:       cfg.SendFn,
		editFn:       cfg.EditFn,
		baseCtx:      ctx,
		summary:      "Working...",
	}
}

// Record ingests a progress event, coalescing bursts and scheduling creation or
// throttled edits. Events arriving after Finish are ignored.
func (c *ProgressCard) Record(ev ProgressEvent) {
	if c == nil || c.mode == ProgressModeOff || c.sendFn == nil {
		return
	}

	c.mu.Lock()
	if c.done {
		c.mu.Unlock()
		return
	}

	c.applyEventLocked(ev)
	c.dirty = true

	if !c.started {
		c.started = true
		if c.createDelay > 0 {
			c.createTimer = time.AfterFunc(c.createDelay, c.onCreateTimer)
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		c.flush(c.baseCtx, false)
		return
	}

	if c.eventID == "" {
		// Still waiting for delayed creation; state update is coalesced.
		c.mu.Unlock()
		return
	}

	c.scheduleEditLocked()
	c.mu.Unlock()
}

// Finish locks the card in terminal state and flushes one final edit if a card
// was already created. If the run completed before CreateDelay, no card is
// created. Errors from SendFn/EditFn never fail or panic.
func (c *ProgressCard) Finish(ctx context.Context, summary string) {
	if c == nil || c.mode == ProgressModeOff {
		return
	}
	if ctx == nil {
		ctx = c.baseCtx
	}

	c.mu.Lock()
	if c.done {
		c.mu.Unlock()
		return
	}
	c.done = true
	if c.createTimer != nil {
		c.createTimer.Stop()
		c.createTimer = nil
	}
	if c.editTimer != nil {
		c.editTimer.Stop()
		c.editTimer = nil
	}
	if summary != "" {
		c.summary = sanitizeProgressText(summary)
	} else if c.summary == "" || c.summary == "Working..." {
		c.summary = "Done"
	}
	c.dirty = true
	c.mu.Unlock()

	// Wait for any in-flight create/edit, then send terminal edit ONLY if a card exists.
	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	eventID := c.eventID
	msg := c.renderLocked()
	nextAllowed := c.nextAllowed
	c.dirty = false
	c.mu.Unlock()

	if eventID != "" && c.editFn != nil {
		ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
		for {
			if wait := time.Until(nextAllowed); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			err := c.editFn(ctx, eventID, progressMsgType, msg)
			now := time.Now()
			delay := matrixRetryDelay(err, now)
			if delay <= 0 || ctx.Err() != nil {
				return
			}
			nextAllowed = now.Add(delay)
		}
	}
}

// EventID returns the created Matrix event ID, or empty if none was sent.
func (c *ProgressCard) EventID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventID
}

func (c *ProgressCard) onCreateTimer() {
	c.mu.Lock()
	c.createTimer = nil
	c.mu.Unlock()
	c.flush(c.baseCtx, true)
}

func (c *ProgressCard) onEditTimer() {
	c.mu.Lock()
	c.editTimer = nil
	if c.done || !c.dirty || c.eventID == "" {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	c.flush(c.baseCtx, false)
}

func (c *ProgressCard) scheduleEditLocked() {
	if c.editTimer != nil || c.done {
		return
	}
	wait := max(time.Until(c.nextAllowed), c.editInterval-time.Since(c.lastFlush))
	if wait < 0 {
		wait = 0
	}
	c.editTimer = time.AfterFunc(wait, c.onEditTimer)
}

func (c *ProgressCard) retryFlushLocked(wait time.Duration) {
	if c.eventID == "" {
		if c.createTimer == nil {
			c.createTimer = time.AfterFunc(wait, c.onCreateTimer)
		}
	} else {
		c.scheduleEditLocked()
	}
}

func matrixRetryDelay(err error, now time.Time) time.Duration {
	var response mautrix.RespError
	var httpErr mautrix.HTTPError
	var responsePtr *mautrix.RespError
	var httpPtr *mautrix.HTTPError
	if errors.As(err, &httpPtr) {
		httpErr = *httpPtr
	} else {
		errors.As(err, &httpErr)
	}
	if errors.As(err, &responsePtr) {
		response = *responsePtr
	} else {
		errors.As(err, &response)
	}
	if httpErr.RespError != nil {
		response = *httpErr.RespError
	}
	if !httpErr.IsStatus(http.StatusTooManyRequests) && response.StatusCode != http.StatusTooManyRequests && response.ErrCode != "M_LIMIT_EXCEEDED" {
		return 0
	}
	var delay time.Duration
	if ms, e := strconv.ParseFloat(fmt.Sprint(response.ExtraData["retry_after_ms"]), 64); e == nil && ms > 0 && ms < float64((1<<63-1)/time.Millisecond) {
		delay = time.Duration(ms * float64(time.Millisecond))
	}
	header := http.Header{}
	for name, value := range response.ExtraHeader {
		header.Set(name, value)
	}
	if httpErr.Response != nil && httpErr.Response.Header.Get("Retry-After") != "" {
		header.Set("Retry-After", httpErr.Response.Header.Get("Retry-After"))
	}
	value := header.Get("Retry-After")
	if seconds, e := strconv.ParseInt(value, 10, 64); e == nil && seconds > 0 && seconds <= (1<<63-1)/int64(time.Second) {
		delay = max(delay, time.Duration(seconds)*time.Second)
	} else if deadline, e := http.ParseTime(value); e == nil {
		delay = max(delay, deadline.Sub(now))
	}
	if delay <= 0 {
		return 5 * time.Second
	}
	return delay
}

func (c *ProgressCard) flush(ctx context.Context, fromCreateTimer bool) {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	if c.done || ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	if fromCreateTimer && c.eventID != "" {
		c.mu.Unlock()
		return
	}
	if wait := time.Until(c.nextAllowed); wait > 0 {
		c.retryFlushLocked(wait)
		c.mu.Unlock()
		return
	}
	msg := c.renderLocked()
	eventID := c.eventID
	c.dirty = false
	c.mu.Unlock()

	if eventID == "" {
		if c.sendFn == nil {
			return
		}
		id, err := c.sendFn(ctx, progressMsgType, msg)
		if err != nil || id == "" {
			c.recordFlush(err)
			return
		}
		c.mu.Lock()
		c.eventID = id
		c.lastFlush = time.Now()
		// If more updates arrived while creating and we are not done, schedule an edit.
		if c.dirty && !c.done {
			c.scheduleEditLocked()
		}
		c.mu.Unlock()
		return
	}

	if c.editFn == nil {
		return
	}
	c.recordFlush(c.editFn(ctx, eventID, progressMsgType, msg))
}

func (c *ProgressCard) recordFlush(err error) {
	c.mu.Lock()
	c.lastFlush = time.Now()
	if delay := matrixRetryDelay(err, c.lastFlush); delay > 0 {
		c.nextAllowed = c.lastFlush.Add(delay)
		c.dirty = true
		if !c.done {
			c.retryFlushLocked(delay)
		}
		c.mu.Unlock()
		return
	}
	if c.dirty && !c.done {
		c.scheduleEditLocked()
	}
	c.mu.Unlock()
}

func (c *ProgressCard) applyEventLocked(ev ProgressEvent) {
	at := ev.At
	if at.IsZero() {
		at = time.Now()
	}
	label := sanitizeProgressText(ev.Label)
	detail := sanitizeProgressText(ev.Detail)
	status := sanitizeProgressText(ev.Status)

	switch ev.Kind {
	case ProgressPhase:
		if label != "" {
			c.summary = label
		}
		c.appendEntryLocked(ProgressEntry{Label: label, Detail: detail, Status: status, At: at})
	case ProgressToolStart:
		if label != "" {
			c.summary = "Running " + label
		}
		// Omit raw command arguments; keep only safe redacted short detail.
		if isCommandTool(ev.Label) {
			detail = ""
		}
		c.appendEntryLocked(ProgressEntry{Label: label, Detail: detail, Status: "running", At: at})
	case ProgressToolEnd:
		st := status
		if st == "" {
			st = "done"
		}
		if label != "" {
			c.summary = fmt.Sprintf("%s (%s)", label, st)
		}
		if isCommandTool(ev.Label) {
			detail = ""
		}
		c.appendEntryLocked(ProgressEntry{Label: label, Detail: detail, Status: st, At: at})
	case ProgressPlanUpdated:
		if len(ev.Todos) > 0 {
			copied := make([]TodoItem, len(ev.Todos))
			for i, item := range ev.Todos {
				copied[i] = TodoItem{
					Task:   sanitizeProgressText(item.Task),
					Status: normalizeTodoStatus(item.Status),
				}
			}
			c.todos = copied
		} else {
			c.todos = nil
		}
		if label != "" {
			c.summary = label
		}
	case ProgressWaiting:
		if label != "" {
			c.summary = "Waiting: " + label
		} else {
			c.summary = "Waiting..."
		}
		c.appendEntryLocked(ProgressEntry{Label: "waiting", Detail: detail, Status: "waiting", At: at})
	case ProgressDone:
		if label != "" {
			c.summary = label
		} else {
			c.summary = "Done"
		}
	default:
		if label != "" {
			c.summary = label
		}
		c.appendEntryLocked(ProgressEntry{Label: label, Detail: detail, Status: status, At: at})
	}
}

func (c *ProgressCard) appendEntryLocked(entry ProgressEntry) {
	if entry.Label == "" && entry.Detail == "" {
		return
	}
	c.entries = append(c.entries, entry)
	if len(c.entries) > c.maxEntries {
		drop := len(c.entries) - c.maxEntries
		c.overflow += drop
		c.entries = append([]ProgressEntry(nil), c.entries[drop:]...)
	}
}

func (c *ProgressCard) renderLocked() FormattedMessage {
	summary := c.summary
	if summary == "" {
		summary = "Working..."
	}

	if c.mode == ProgressModeMinimal {
		return FormattedMessage{
			Body: summary,
			HTML: html.EscapeString(summary),
		}
	}

	var rich, plain strings.Builder
	plain.WriteString(summary)
	rich.WriteString("<details><summary>")
	rich.WriteString(html.EscapeString(summary))
	rich.WriteString("</summary>")

	if c.overflow > 0 {
		fmt.Fprintf(&rich, "<p><em>(+%d earlier steps)</em></p>", c.overflow)
		fmt.Fprintf(&plain, "\n(+%d earlier steps)", c.overflow)
	}
	if len(c.entries) > 0 {
		rich.WriteString("<ul>")
		for _, e := range c.entries {
			fmt.Fprintf(&plain, "\n- %s [%s]", e.Label, e.Status)
			if e.Detail != "" {
				fmt.Fprintf(&plain, ": %s", e.Detail)
			}
			rich.WriteString("<li>")
			if e.Label != "" {
				rich.WriteString(html.EscapeString(e.Label))
			}
			if e.Status != "" {
				rich.WriteString(" [")
				rich.WriteString(html.EscapeString(e.Status))
				rich.WriteString("]")
			}
			if e.Detail != "" {
				rich.WriteString(": ")
				rich.WriteString(html.EscapeString(e.Detail))
			}
			rich.WriteString("</li>")
		}
		rich.WriteString("</ul>")
	}
	if len(c.todos) > 0 {
		plain.WriteString("\nTodos")
		rich.WriteString("<p><strong>Todos</strong></p><ul>")
		for _, t := range c.todos {
			fmt.Fprintf(&plain, "\n- [%s] %s", t.Status, t.Task)
			fmt.Fprintf(&rich, "<li>[%s] %s</li>", html.EscapeString(t.Status), html.EscapeString(t.Task))
		}
		rich.WriteString("</ul>")
	}
	rich.WriteString("</details>")

	return FormattedMessage{
		Body: plain.String(),
		HTML: rich.String(),
	}
}

func isCommandTool(label string) bool {
	l := strings.ToLower(strings.TrimSpace(label))
	return l == "bash" || l == "shell" || l == "exec"
}

func normalizeTodoStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pending", "in_progress", "done":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "pending"
	}
}

var (
	secretBearerRe = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-~+/]+=*`)
	secretKVRe     = regexp.MustCompile(`(?i)\b(api[_-]?key|token|secret|password|authorization)\s*[:=]\s*[^\s,;]+`)
)

func sanitizeProgressText(s string) string {
	if s == "" {
		return ""
	}
	// Flatten newlines for single-line card entries and redact common secret patterns.
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.TrimSpace(s)
	s = secretBearerRe.ReplaceAllString(s, "Bearer [redacted]")
	s = secretKVRe.ReplaceAllString(s, "$1=[redacted]")
	if len(s) > maxDetailChars {
		s = takeUTF8Prefix(s, maxDetailChars-3) + "..."
	}
	return s
}
