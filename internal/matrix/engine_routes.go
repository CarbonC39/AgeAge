package matrix

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"ageage/internal/config"
	"ageage/internal/store"

	xhtml "golang.org/x/net/html"
	"maunium.net/go/mautrix/id"
)

type turnJob struct {
	input       TurnInput
	attachments []Attachment
	command     Command
}

type runSlot struct {
	ctx       context.Context
	cancel    context.CancelFunc
	sessionID string
	queue     []turnJob
}

type answerTask struct {
	cancel context.CancelFunc
}

func canTrigger(cfg config.MatrixConfig, sender string, cmd Command) bool {
	return slices.Contains(cfg.TriggerUsers, sender) || (cmd.Name != "" && slices.Contains(cfg.AdminUsers, sender))
}

func (e *Engine) dispatch(ctx context.Context, now time.Time, messages []liveMessage) {
	var skills, workflows []string
	if e.runtime != nil && len(messages) != 0 {
		skills, workflows = e.runtime.SkillAndWorkflowNames()
	}
	for _, msg := range messages {
		if ctx.Err() != nil {
			return
		}
		if msg.eventID == "" {
			continue
		}
		cfg := e.configSnapshot()
		if err := e.checkRoom(ctx, msg.room); err != nil {
			e.logger.Debug("Matrix route unavailable", "event_id", msg.eventID, "error", err)
			continue
		}
		msg.command = ParseCommand(msg.text)
		trigger := canTrigger(cfg, msg.sender, msg.command)
		approver := slices.Contains(cfg.ApproverUsers, msg.sender)
		if !trigger && !approver {
			continue
		}
		if msg.command.stop() && trigger {
			e.stop(ctx, msg)
			continue
		}

		decision := e.approvals != nil && msg.attachment == nil && IsApprovalReply(msg.replyTo, msg.text)
		if decision && !approver {
			// Keep explicit decisions out of ask_user and normal turns.
			_, card := e.approvals.PendingCardThread(msg.room, msg.replyTo)
			if card || strings.Contains(msg.text, "#") {
				e.logger.Debug("Matrix approval attempt from non-approver", "event_id", msg.eventID)
				continue
			}
		}
		approval := approver && decision
		if approval || (trigger && !msg.reaction && e.askUser != nil) {
			session, err := e.activeSession(ctx, msg.scope)
			if err != nil {
				e.logger.Warn("Matrix session lookup failed", "event_id", msg.eventID, "error", err)
				if approval || msg.direct || isCommand(msg) || e.addressed(ctx, msg) {
					e.replyAsync(msg, requestErrorText(err))
				}
				continue
			}
			if session.ID != "" {
				if approval {
					handled, reply := e.approvals.ResolveReply(msg.room, msg.thread, session.ID, msg.sender, msg.replyTo, msg.text)
					if handled {
						e.replyAsync(msg, reply)
						continue
					}
				}
				if !msg.reaction && trigger && e.askUser != nil && e.askUser.HasPending(msg.room, msg.thread, session.ID, msg.sender) {
					msg.askSession = session.ID
					e.collect(now, msg)
					continue
				}
			}
		}
		if !trigger || msg.reaction {
			continue
		}
		msg.skill, msg.workflow = msg.command.extension(skills, workflows)
		if msg.command.Name == "reload" {
			for key := range e.groups {
				e.flushGroup(key)
			}
			input := TurnInput{RoomID: msg.room, ThreadID: msg.thread, SenderID: msg.sender, EventID: msg.eventID}
			reply, err := e.command(ctx, input, msg.command)
			e.launch(func(ctx context.Context) { e.commandReply(ctx, input, reply, err) })
			if e.runtime != nil {
				skills, workflows = e.runtime.SkillAndWorkflowNames()
			}
			continue
		}
		msg.wake = msg.direct || msg.command.Escaped || isCommand(msg) || e.addressed(ctx, msg)
		if msg.command.Escaped {
			msg.text = msg.command.Literal
		}
		if msg.wake && msg.text == "" && msg.attachment != nil && msg.msg.FileName == "" &&
			e.bodyMentions(msg.msg.Body) {
			msg.text = msg.msg.Body
		}
		e.collect(now, msg)
	}
}

func (e *Engine) flushGroup(key groupKey) {
	group := e.groups[key]
	if group == nil {
		return
	}
	group.timer.Stop()
	delete(e.groups, key)
	first := group.first
	input, attachments, ready := e.coalescer.prepare(time.Now(), *group)
	if !ready {
		return
	}
	if input.Text == "" && len(attachments) == 0 && !isCommand(first) {
		e.logger.Debug("Empty Matrix input ignored", "event_id", first.eventID)
		return
	}
	job := turnJob{input: input, attachments: attachments, command: first.command}
	if first.askSession != "" {
		e.startAnswer(first.scope, job)
	} else {
		e.enqueue(first.scope, job, false)
	}
}

// IsApprovalReply requires a reply target or an explicit request ID.
func IsApprovalReply(replyTo, text string) bool {
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) == 1 && replyTo == "" {
		return false
	}
	if len(fields) == 2 {
		if strings.HasPrefix(fields[0], "#") && len(fields[0]) > 1 {
			fields = fields[1:]
		} else if strings.HasPrefix(fields[1], "#") && len(fields[1]) > 1 {
			fields = fields[:1]
		}
	}
	if len(fields) != 1 {
		return false
	}
	switch fields[0] {
	case "y", "a", "n":
		return true
	default:
		return false
	}
}

func (e *Engine) addressed(ctx context.Context, msg liveMessage) bool {
	if msg.msg.Mentions != nil && slices.Contains(msg.msg.Mentions.UserIDs, id.UserID(e.bot)) {
		return true
	}
	if e.bodyMentions(msg.msg.Body) || matrixPill(msg.msg.FormattedBody, e.bot) {
		return true
	}
	if msg.replyTo == "" {
		return false
	}
	entry, found, err := e.db.GetRoomEvent(ctx, msg.room, msg.replyTo)
	if err != nil {
		e.logger.Warn("Matrix reply lookup failed", "room_id", msg.room, "error", err)
		return false
	}
	if found {
		return !entry.Redacted && entry.SenderID == e.bot
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	target, err := e.transport.GetEvent(lookup, id.RoomID(msg.room), id.EventID(msg.replyTo))
	if err != nil {
		e.logger.Warn("Matrix reply fetch failed", "event_id", msg.eventID, "error", err)
	}
	return err == nil && target != nil && string(target.Sender) == e.bot && target.Unsigned.RedactedBecause == nil
}

func (e *Engine) bodyMentions(body string) bool {
	return mentionsName(body, e.bot)
}

func mentionsName(text, name string) bool {
	if name == "" {
		return false
	}
	text, name = strings.ToLower(text), strings.ToLower(name)
	isWord := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '@'
	}
	extendsMXID := func(rest string) bool {
		if rest == "" {
			return false
		}
		r, size := utf8.DecodeRuneInString(rest)
		if isWord(r) {
			return true
		}
		if r == '.' || r == '-' || r == ':' {
			next, _ := utf8.DecodeRuneInString(rest[size:])
			return isWord(next)
		}
		return false
	}
	for offset := 0; offset < len(text); {
		index := strings.Index(text[offset:], name)
		if index < 0 {
			return false
		}
		start := offset + index
		end := start + len(name)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		if !isWord(before) && !extendsMXID(text[end:]) {
			return true
		}
		offset = end
	}
	return false
}

func matrixPill(html, bot string) bool {
	tokens := xhtml.NewTokenizer(strings.NewReader(html))
	quoted := 0
	for {
		switch tokens.Next() {
		case xhtml.ErrorToken:
			return false
		case xhtml.EndTagToken:
			if tokens.Token().Data == "mx-reply" && quoted > 0 {
				quoted--
			}
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			token := tokens.Token()
			if token.Data == "mx-reply" && token.Type == xhtml.StartTagToken {
				quoted++
			}
			if quoted > 0 || token.Data != "a" {
				continue
			}
			for _, attr := range token.Attr {
				if attr.Key != "href" {
					continue
				}
				link, err := url.Parse(attr.Val)
				if err != nil || link.Scheme != "https" || !strings.EqualFold(link.Host, "matrix.to") ||
					link.User != nil || (link.Path != "" && link.Path != "/") {
					continue
				}
				target, _, _ := strings.Cut(strings.TrimPrefix(link.Fragment, "/"), "?")
				if target == bot {
					return true
				}
			}
		}
	}
}

func (e *Engine) activeSession(ctx context.Context, key scope) (store.Session, error) {
	sessions, err := e.db.ListSessions(ctx, key.room, key.thread)
	for _, session := range sessions {
		if session.IsActive {
			return session, nil
		}
	}
	return store.Session{}, err
}

func (e *Engine) stop(ctx context.Context, msg liveMessage) {
	buffered := false
	for key, group := range e.groups {
		if key.scope == msg.scope {
			buffered = buffered || group.first.wake || group.first.askSession != ""
			e.discardGroup(key, "stop")
		}
	}
	e.mu.Lock()
	slot := e.slots[msg.scope]
	var sessionID string
	if slot != nil {
		slot.cancel()
		slot.queue = nil
		sessionID = slot.sessionID
	}
	for task := range e.answers[msg.scope] {
		task.cancel()
	}
	e.mu.Unlock()
	if sessionID == "" {
		session, err := e.activeSession(ctx, msg.scope)
		if err != nil {
			e.logger.Warn("Matrix stop session lookup failed", "event_id", msg.eventID, "error", err)
			if slot == nil && !buffered {
				e.replyAsync(msg, requestErrorText(err))
				return
			}
		}
		sessionID = session.ID
	}
	stopped := sessionID != "" && e.runtime != nil && e.runtime.StopSession(sessionID)
	if stopped || slot != nil || buffered {
		e.replyAsync(msg, "Cancellation requested.")
	} else {
		e.replyAsync(msg, "No active run to stop.")
	}
}

func (e *Engine) launch(work func(context.Context)) {
	ctx, finish, err := e.begin(e.ctx)
	if err != nil {
		e.logger.Debug("Matrix route task skipped", "error", err)
		return
	}
	go func() {
		defer finish()
		work(ctx)
	}()
}

func (e *Engine) replyAsync(msg liveMessage, text string) {
	if text == "" {
		return
	}
	e.launch(func(ctx context.Context) {
		e.reply(ctx, TurnInput{RoomID: msg.room, ThreadID: msg.thread, EventID: msg.eventID}, "route", FormattedMessage{Body: text})
	})
}

func (e *Engine) routeCommand(msg liveMessage) {
	input := TurnInput{RoomID: msg.room, ThreadID: msg.thread, SenderID: msg.sender, EventID: msg.eventID}
	sub, _ := splitArgument(msg.command.Args)
	switch msg.command.Name {
	case "help", "status", "cred", "sessions":
	case "session":
		if sub != "" && sub != "list" {
			e.enqueue(msg.scope, turnJob{input: input, command: msg.command}, true)
			return
		}
	default:
		e.enqueue(msg.scope, turnJob{input: input, command: msg.command}, true)
		return
	}
	e.launch(func(ctx context.Context) {
		reply, err := e.command(ctx, input, msg.command)
		e.commandReply(ctx, input, reply, err)
	})
}

func (e *Engine) enqueue(key scope, job turnJob, exclusive bool) {
	e.mu.Lock()
	if e.closed || e.ctx.Err() != nil || !e.roomReadyLocked(key.room) {
		e.mu.Unlock()
		e.logger.Debug("Matrix work skipped during shutdown or room change", "event_id", job.input.EventID)
		return
	}
	if slot := e.slots[key]; slot != nil {
		full := len(slot.queue) >= 16
		// A canceled worker owns cleanup. Its queue now contains only post-stop work.
		busy := full || (exclusive && (slot.ctx.Err() == nil || len(slot.queue) > 0))
		if !busy {
			slot.queue = append(slot.queue, job)
		}
		e.mu.Unlock()
		if busy {
			e.launch(func(ctx context.Context) {
				message := "This session is busy. Use !stop first."
				if full {
					message = "This session is busy and its queue is full. Try again later."
				}
				e.reply(ctx, job.input, "busy", FormattedMessage{Body: message})
			})
		}
		return
	}
	ctx, cancel := context.WithCancel(e.ctx)
	slot := &runSlot{ctx: ctx, cancel: cancel, queue: []turnJob{job}}
	e.slots[key] = slot
	e.workers.Add(1)
	e.mu.Unlock()
	go e.runQueue(key, slot)
}

func (e *Engine) runQueue(key scope, slot *runSlot) {
	defer e.workers.Done()
	defer func() { slot.cancel() }()
	for {
		e.mu.Lock()
		if len(slot.queue) == 0 || e.ctx.Err() != nil {
			delete(e.slots, key)
			e.mu.Unlock()
			return
		}
		if slot.ctx.Err() != nil {
			// Renew only after the old turn and its cleanup have returned.
			slot.ctx, slot.cancel = context.WithCancel(e.ctx)
		}
		job := slot.queue[0]
		slot.queue[0] = turnJob{}
		slot.queue = slot.queue[1:]
		slot.sessionID = ""
		e.mu.Unlock()
		cfg := e.configSnapshot()
		if !canTrigger(cfg, job.input.SenderID, job.command) || e.checkRoom(slot.ctx, key.room) != nil {
			e.logger.Debug("Matrix queued work no longer authorized or active", "event_id", job.input.EventID)
			continue
		}
		entry, found, err := e.db.GetRoomEvent(slot.ctx, key.room, job.input.EventID)
		if err != nil {
			e.commandReply(slot.ctx, job.input, FormattedMessage{}, err)
			continue
		}
		if found && entry.Redacted {
			e.logger.Debug("Matrix queued event redacted", "event_id", job.input.EventID)
			continue
		}
		if job.command.builtin() && job.command.Name != "retry" {
			reply, err := e.command(slot.ctx, job.input, job.command)
			e.commandReply(slot.ctx, job.input, reply, err)
			continue
		}
		e.runTurn(slot, job)
	}
}

func (e *Engine) startAnswer(key scope, job turnJob) {
	e.mu.Lock()
	if e.closed || e.ctx.Err() != nil || !e.roomReadyLocked(key.room) {
		e.mu.Unlock()
		e.logger.Debug("Matrix work skipped during shutdown or room change", "event_id", job.input.EventID)
		return
	}
	ctx, cancel := context.WithCancel(e.ctx)
	task := &answerTask{cancel: cancel}
	if e.answers[key] == nil {
		e.answers[key] = make(map[*answerTask]struct{})
	}
	e.answers[key][task] = struct{}{}
	e.workers.Add(1)
	e.mu.Unlock()
	go func() {
		defer e.workers.Done()
		defer cancel()
		defer func() {
			e.mu.Lock()
			delete(e.answers[key], task)
			if len(e.answers[key]) == 0 {
				delete(e.answers, key)
			}
			e.mu.Unlock()
		}()
		input := job.input
		if !slices.Contains(e.configSnapshot().TriggerUsers, input.SenderID) || e.checkRoom(ctx, key.room) != nil {
			e.logger.Debug("Matrix answer no longer authorized or active", "event_id", input.EventID)
			return
		}
		stale := func() {
			if ctx.Err() == nil {
				e.reply(ctx, input, "answer", FormattedMessage{Body: "This question is no longer active. Please resend your message."})
			}
		}
		if !e.askUser.HasPending(input.RoomID, input.ThreadID, input.SessionID, input.SenderID) {
			stale()
			return
		}
		session, err := e.activeSession(ctx, key)
		if err != nil {
			e.commandReply(ctx, input, FormattedMessage{}, err)
			return
		}
		if session.ID != input.SessionID {
			stale()
			return
		}
		release, err := e.stageInput(ctx, &input, session, job.attachments)
		defer release()
		if err != nil {
			e.commandReply(ctx, input, FormattedMessage{}, err)
			return
		}
		if ctx.Err() == nil {
			handled, reply := e.askUser.DeliverAnswer(ctx, input.RoomID, input.ThreadID, input.SessionID, input.SenderID, input)
			if !handled {
				stale()
			} else if reply != "" {
				e.reply(ctx, input, "answer", FormattedMessage{Body: reply})
			}
		}
	}()
}

func splitArgument(args string) (string, string) {
	if i := strings.IndexFunc(args, unicode.IsSpace); i >= 0 {
		return strings.ToLower(args[:i]), strings.TrimSpace(args[i:])
	}
	return strings.ToLower(args), ""
}

func (e *Engine) command(ctx context.Context, input TurnInput, cmd Command) (FormattedMessage, error) {
	key := scope{input.RoomID, input.ThreadID}
	cfg := e.configSnapshot()
	if !canTrigger(cfg, input.SenderID, cmd) || e.checkRoom(ctx, input.RoomID) != nil {
		e.logger.Debug("Matrix command no longer authorized or active", "event_id", input.EventID)
		return FormattedMessage{}, nil
	}
	body := func(text string) (FormattedMessage, error) { return FormattedMessage{Body: text}, nil }
	sub, arg := splitArgument(cmd.Args)
	switch cmd.Name {
	case "help":
		var skills, workflows []string
		if e.runtime != nil {
			skills, workflows = e.runtime.SkillAndWorkflowNames()
		}
		return FormatHelp(skills, workflows), nil
	case "status":
		// Matrix replies are visible to the whole room, including non-admins.
		e.mu.Lock()
		slot := e.slots[key]
		state := "Ready"
		if slot != nil {
			state = "Working"
			if slot.ctx.Err() != nil {
				state = "Stopping"
			}
		}
		agentName := e.agentName
		e.mu.Unlock()
		var status StatusMetrics
		if provider, ok := e.runtime.(interface {
			StatusMetrics(context.Context) StatusMetrics
		}); ok {
			status = provider.StatusMetrics(ctx)
		}
		return formatStatus(agentName, state, e.SyncStatus(), status), nil
	case "reload":
		e.reloadMu.Lock()
		defer e.reloadMu.Unlock()
		cfg := e.configSnapshot()
		if !slices.Contains(cfg.AdminUsers, input.SenderID) {
			return body("Only Matrix administrators can use !reload.")
		}
		if e.runtime == nil {
			return body("Reload is unavailable.")
		}
		if err := e.checkRoom(ctx, input.RoomID); err != nil {
			return FormattedMessage{}, err
		}
		return FormatReloadResult(e.runtime.Reload(ctx)), nil
	case "cred":
		if sub != "list" || arg != "" {
			return body("Usage: !cred list")
		}
		if e.runtime != nil {
			names := slices.Clone(e.runtime.ListCredentials())
			slices.Sort(names)
			if len(names) > 0 {
				return body(strings.Join(names, "\n"))
			}
		}
		return body("No credentials configured.")
	case "sessions":
		return e.sessionCommand(ctx, key, "list", "")
	case "session":
		return e.sessionCommand(ctx, key, sub, arg)
	}
	session, err := e.activeSession(ctx, key)
	if err != nil {
		return FormattedMessage{}, err
	}
	if session.ID == "" {
		return body("No active session.")
	}
	switch cmd.Name {
	case "clear":
		if err := e.db.ClearSession(ctx, session.ID); err != nil {
			return FormattedMessage{}, err
		}
		e.revokeSession(session.ID)
		return body("Session history cleared.")
	case "summarize":
		if e.runtime != nil {
			text, err := e.runtime.SummarizeSession(ctx, session.ID)
			return FormattedMessage{Body: text, HTML: MarkdownToHTML(text)}, err
		}
	case "undo":
		if e.runtime != nil {
			count, err := e.runtime.UndoSession(ctx, session.ID)
			return FormattedMessage{Body: fmt.Sprintf("Removed %d messages from the last turn.", count)}, err
		}
	}
	return body("This command is unavailable.")
}

func (e *Engine) sessionCommand(ctx context.Context, key scope, sub, arg string) (FormattedMessage, error) {
	body := func(text string) (FormattedMessage, error) { return FormattedMessage{Body: text}, nil }
	sessions, err := e.db.ListSessions(ctx, key.room, key.thread)
	if err != nil {
		return FormattedMessage{}, err
	}
	switch sub {
	case "", "list":
		var views []SessionView
		for _, session := range sessions {
			messages, err := e.db.ListMessages(ctx, session.ID)
			if err != nil {
				return FormattedMessage{}, err
			}
			views = append(views, SessionView{
				ID: session.ID, DisplayName: session.DisplayName, IsActive: session.IsActive,
				UpdatedAt: time.UnixMilli(session.UpdatedAt), Messages: len(messages),
			})
		}
		return FormatSessions(views), nil
	case "new":
		if arg == "" {
			arg = "New session"
		}
		session, err := e.db.CreateSession(ctx, key.room, key.thread, arg)
		if err != nil {
			return FormattedMessage{}, err
		}
		if err := e.db.SwitchSession(ctx, key.room, key.thread, session.ID); err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			return FormattedMessage{}, errors.Join(err, e.db.RemoveSession(cleanup, session.ID))
		}
		for _, previous := range sessions {
			if previous.IsActive {
				e.revokeSession(previous.ID)
			}
		}
		return body("Active session: " + session.DisplayName)
	case "switch", "remove":
		selected, ok := findSession(sessions, arg)
		if !ok {
			return body("Choose a unique session ID or name from !sessions.")
		}
		if sub == "switch" {
			if err := e.db.SwitchSession(ctx, key.room, key.thread, selected.ID); err != nil {
				return FormattedMessage{}, err
			}
			for _, previous := range sessions {
				if previous.IsActive && previous.ID != selected.ID {
					e.revokeSession(previous.ID)
				}
			}
			return body("Active session: " + selected.DisplayName)
		}
		if err := e.db.RemoveSession(ctx, selected.ID); err != nil {
			return FormattedMessage{}, err
		}
		e.revokeSession(selected.ID)
		return body("Session removed.")
	default:
		return body("Usage: !session [list|new|switch|remove|abort]")
	}
}

func (e *Engine) revokeSession(sessionID string) {
	if e.runtime != nil {
		e.runtime.StopSession(sessionID)
	}
}

func findSession(sessions []store.Session, arg string) (store.Session, bool) {
	if arg == "" {
		return store.Session{}, false
	}
	var selected store.Session
	for _, session := range sessions {
		if session.ID == arg {
			return session, true
		}
	}
	for _, session := range sessions {
		if strings.EqualFold(session.DisplayName, arg) || strings.HasPrefix(session.ID, arg) {
			if selected.ID != "" {
				return store.Session{}, false
			}
			selected = session
		}
	}
	return selected, selected.ID != ""
}

// StatusMetrics contains daemon metrics safe to display in a Matrix room.
type StatusMetrics struct {
	Available, StorageAvailable  bool
	LastPromptTokens, ActiveRuns int
	CacheHitRatio                float64
	DiskBytes, StagedBytes       int64
	RecentErrorAt                time.Time
}

func formatStatus(agentName, state string, sync SyncStatus, status StatusMetrics) FormattedMessage {
	title := strings.TrimSpace(agentName)
	if title == "" {
		title = "AgeAge"
	}
	syncState := "Offline"
	if sync.Connected {
		syncState = "Connected"
	}
	if !sync.LastSyncAt.IsZero() {
		syncState += " · last sync " + sync.LastSyncAt.UTC().Format(time.RFC3339)
	}
	usage := "cache_hit_ratio unavailable · last_prompt_tokens unavailable"
	if status.Available {
		usage = fmt.Sprintf("cache_hit_ratio %.2f · last_prompt_tokens %d · %d active runs",
			status.CacheHitRatio, status.LastPromptTokens, status.ActiveRuns)
	}
	disk := "Disk usage unavailable"
	if status.StorageAvailable {
		disk = fmt.Sprintf("Disk %s · staged %s", formatByteSize(status.DiskBytes), formatByteSize(status.StagedBytes))
	}
	recent := "Recent errors · none"
	if !status.RecentErrorAt.IsZero() {
		recent = "Recent error · daemon operation failed at " + status.RecentErrorAt.UTC().Format(time.RFC3339)
	}
	lines := []string{" · " + state, usage, "Sync · " + syncState, disk, recent}
	body := title + strings.Join(lines, "\n")
	for i, line := range lines {
		lines[i] = html.EscapeString(line)
	}
	return FormattedMessage{Body: body, HTML: "<strong>" + html.EscapeString(title) + "</strong>" + strings.Join(lines, "<br/>")}
}

func formatByteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 3; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}

// RequestError contains only diagnostics the callback has cleared for the room.
type RequestError struct {
	Category  string
	Message   string
	Retryable bool
}

func (e *RequestError) Error() string {
	return fmt.Sprintf("%s (category=%s, retryable=%t)", e.Message, e.Category, e.Retryable)
}

func requestErrorText(err error) string {
	var public *RequestError
	switch {
	case errors.As(err, &public):
		return public.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "Matrix request timed out (retryable=true)."
	case errors.Is(err, store.ErrNotFound):
		return "The requested record was not found (retryable=false)."
	case errors.Is(err, ErrDownloadTooLarge), errors.Is(err, store.ErrStagedTooLarge):
		return "Attachment exceeds the download or staging limit (retryable=false)."
	case errors.Is(err, store.ErrStagedQuota):
		return "Attachment exceeds the available staging quota (retryable=false)."
	}
	return "The Matrix request failed (retryable=false). Check the daemon log for details."
}

func (e *Engine) commandReply(ctx context.Context, input TurnInput, reply FormattedMessage, err error) {
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		e.logger.Warn("Matrix request failed", "room_id", input.RoomID, "error", err)
		reply = FormattedMessage{Body: requestErrorText(err)}
	}
	e.reply(ctx, input, "command", reply)
}
