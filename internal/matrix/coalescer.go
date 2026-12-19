package matrix

import (
	"encoding/json"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"ageage/internal/store"

	"maunium.net/go/mautrix/event"
)

const attachmentBufferTTL = 15 * time.Second

type scope struct {
	room, thread string
}

type senderScope struct {
	scope
	sender string
}

// Attachment describes an observed media event without fetching its content.
type Attachment struct {
	EventID  string `json:"event_id"`
	MXCURI   string `json:"mxc_uri"`
	MIME     string `json:"mime"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

type logMetadata struct {
	Attachment *Attachment `json:"attachment,omitempty"`
}

type liveMessage struct {
	senderScope
	eventID, replyTo, text string
	ingestSeq, originTS    int64
	reaction               bool
	msg                    *event.MessageEventContent
	attachment             *Attachment
	command                Command
	skill, workflow        string
	wake, direct           bool
	askSession             string
}

const mergeWindow = 500 * time.Millisecond

type groupKey struct {
	scope
	answerSession, answerSender string
}

type messageGroup struct {
	deadline time.Time
	timer    *time.Timer
	first    liveMessage
	items    []liveMessage
}

type bufferedAttachment struct {
	attachment Attachment
	expires    time.Time
}

// Coalescer groups live timeline messages and keeps short-lived media metadata.
type Coalescer struct {
	mu      sync.Mutex
	pending map[senderScope][]bufferedAttachment
	timer   *time.Timer
}

func (c *Coalescer) expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked(now)
}

func (c *Coalescer) expireLocked(now time.Time) {
	for key, attachments := range c.pending {
		attachments = slices.DeleteFunc(attachments, func(item bufferedAttachment) bool {
			return !now.Before(item.expires)
		})
		if len(attachments) == 0 {
			delete(c.pending, key)
		} else {
			c.pending[key] = attachments
		}
	}
}

func (c *Coalescer) scheduleExpiryLocked() {
	if c.timer != nil {
		return
	}
	var next time.Time
	for _, items := range c.pending {
		for _, item := range items {
			if next.IsZero() || item.expires.Before(next) {
				next = item.expires
			}
		}
	}
	if !next.IsZero() {
		c.timer = time.AfterFunc(time.Until(next), func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.timer = nil
			c.expireLocked(time.Now())
			c.scheduleExpiryLocked()
		})
	}
}

func (c *Coalescer) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	clear(c.pending)
}

func (c *Coalescer) forgetRoom(roomID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.pending {
		if key.room == roomID {
			delete(c.pending, key)
		}
	}
}

func (c *Coalescer) forgetEvent(roomID, eventID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, attachments := range c.pending {
		if key.room != roomID {
			continue
		}
		attachments = slices.DeleteFunc(attachments, func(item bufferedAttachment) bool {
			return item.attachment.EventID == eventID
		})
		if len(attachments) == 0 {
			delete(c.pending, key)
		} else {
			c.pending[key] = attachments
		}
	}
}

// The fixed window bounds latency even for a continuous stream. Server
// timestamps also separate distant events delivered in a single catch-up sync.
func (g *messageGroup) accepts(now time.Time, msg liveMessage) bool {
	first := g.items[0]
	if !now.Before(g.deadline) || first.senderScope != msg.senderScope {
		return false
	}
	if first.originTS != 0 && msg.originTS != 0 {
		gap := msg.originTS - first.originTS
		if gap < 0 || gap >= mergeWindow.Milliseconds() {
			return false
		}
	}
	return msg.askSession != "" || (first.replyTo == msg.replyTo && !(isCommand(g.first) && isCommand(msg)))
}

func (g *messageGroup) add(msg liveMessage) {
	if len(g.items) == 0 || (msg.askSession == "" && msg.wake && (!g.first.wake || isCommand(msg) ||
		(!isCommand(g.first) && g.first.attachment != nil && msg.attachment == nil))) {
		g.first = msg
	}
	g.items = append(g.items, msg)
}

func (e *Engine) redactBuffered(room, eventID string) {
	e.coalescer.forgetEvent(room, eventID)
	for key, g := range e.groups {
		if key.room != room {
			continue
		}
		i := slices.IndexFunc(g.items, func(msg liveMessage) bool { return msg.eventID == eventID })
		if i < 0 {
			continue
		}
		if len(g.items) == 1 {
			e.discardGroup(key, "redaction")
			return
		}
		// Re-elect the trigger in case the redacted event supplied the mention or command.
		items := slices.Delete(g.items, i, i+1)
		g.items = items[:0]
		for _, msg := range items {
			g.add(msg)
		}
		return
	}
}

// routeMu serializes timer delivery with commands, cancellation and sync.
func (e *Engine) collect(now time.Time, msg liveMessage) {
	key := groupKey{scope: msg.scope}
	if msg.askSession != "" {
		key.answerSession, key.answerSender = msg.askSession, msg.sender
	} else if standalone(msg) {
		e.flushGroup(key)
		e.routeCommand(msg)
		return
	}
	if g := e.groups[key]; g != nil {
		if g.accepts(now, msg) {
			g.add(msg)
			return
		}
		e.flushGroup(key)
	}
	// Start the media TTL at arrival when there is no preceding prompt.
	if !msg.wake && msg.askSession == "" && msg.attachment != nil && msg.text == "" {
		e.coalescer.prepare(now, messageGroup{first: msg, items: []liveMessage{msg}})
		return
	}
	if e.groups == nil {
		e.groups = make(map[groupKey]*messageGroup)
	}
	g := &messageGroup{first: msg, items: []liveMessage{msg}, deadline: now.Add(mergeWindow)}
	e.groups[key] = g
	g.timer = time.AfterFunc(time.Until(g.deadline), func() {
		e.routeMu.Lock()
		defer e.routeMu.Unlock()
		if e.groups[key] == g && e.ctx.Err() == nil {
			e.flushGroup(key)
		}
	})
}

func (e *Engine) discardGroup(key groupKey, reason string) {
	g := e.groups[key]
	g.timer.Stop()
	delete(e.groups, key)
	e.logger.Debug("Matrix message group discarded", "event_id", g.first.eventID, "count", len(g.items), "reason", reason)
}

func isCommand(msg liveMessage) bool {
	return msg.command.builtin() || msg.skill != "" || msg.workflow != ""
}

func standalone(msg liveMessage) bool {
	return msg.command.builtin() && msg.command.Name != "retry"
}

func (c *Coalescer) prepare(now time.Time, group messageGroup) (TurnInput, []Attachment, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	first := group.first
	if first.eventID == "" {
		return TurnInput{}, nil, false
	}
	if !first.wake && first.askSession == "" {
		if c.pending == nil {
			c.pending = make(map[senderScope][]bufferedAttachment)
		}
		for _, item := range group.items {
			if item.attachment != nil {
				c.pending[first.senderScope] = append(c.pending[first.senderScope], bufferedAttachment{
					attachment: *item.attachment, expires: now.Add(attachmentBufferTTL),
				})
			}
		}
		c.scheduleExpiryLocked()
		return TurnInput{}, nil, false
	}
	input := TurnInput{
		RoomID: first.room, ThreadID: first.thread, SenderID: first.sender,
		EventID: first.eventID, ReplyToEventID: first.replyTo, IngestSeq: first.ingestSeq,
		Skill: first.skill, Workflow: first.workflow,
		SessionID: first.askSession,
	}
	if first.askSession == "" && isCommand(first) {
		input.Args = first.command.Args
	}
	var attachments []Attachment
	var text []string
	for _, item := range c.pending[first.senderScope] {
		if now.Before(item.expires) {
			attachments = append(attachments, item.attachment)
		}
	}
	delete(c.pending, first.senderScope)
	for _, item := range group.items {
		if item.attachment != nil {
			attachments = append(attachments, *item.attachment)
		}
		if item.text != "" && (item.askSession != "" || !isCommand(item)) {
			text = append(text, item.text)
		}
	}
	input.Text = strings.Join(text, "\n")
	return input, attachments, true
}

func attachmentFromContent(eventID string, msg *event.MessageEventContent) *Attachment {
	switch msg.MsgType {
	case event.MsgImage, event.MsgFile, event.MsgAudio, event.MsgVideo:
	default:
		return nil
	}
	if _, err := parseMXC(string(msg.URL)); err != nil {
		return nil
	}
	attachment := &Attachment{EventID: eventID, MXCURI: string(msg.URL)}
	attachment.Filename = mediaFilename(msg.FileName)
	if msg.FileName == "" {
		attachment.Filename = mediaFilename(msg.Body)
	}
	if msg.Info != nil {
		attachment.MIME = msg.Info.MimeType
		attachment.Size = int64(msg.Info.Size)
	}
	return attachment
}

func mediaFilename(name string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if name == "." || name == "/" || name == ".." || strings.ContainsAny(name, "\x00\r\n") {
		return "attachment"
	}
	return name
}

func loggedAttachment(entry store.RoomLogEvent) (*Attachment, error) {
	var meta logMetadata
	if err := json.Unmarshal([]byte(entry.MetaJSON), &meta); err != nil {
		return nil, err
	}
	return meta.Attachment, nil
}
