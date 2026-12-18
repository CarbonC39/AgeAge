package matrix

import (
	"context"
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
	ingestSeq              int64
	msg                    *event.MessageEventContent
	attachment             *Attachment
	command                Command
	skill, workflow        string
	wake, direct           bool
	askSession             string
}

type messageGroup struct {
	first liveMessage
	items []liveMessage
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

// groupMessages preserves timeline order within each answer or turn. Pending
// questions have their own grouping scope, even if other senders interleave.
func groupMessages(messages []liveMessage) []messageGroup {
	type answerKey struct {
		senderScope
		session string
	}
	var groups []messageGroup
	answers := make(map[answerKey]int)
	previous := -1
	for _, msg := range messages {
		if msg.eventID == "" {
			previous = -1
			continue
		}
		if msg.askSession != "" {
			previous = -1
			key := answerKey{msg.senderScope, msg.askSession}
			if index, ok := answers[key]; ok {
				groups[index].items = append(groups[index].items, msg)
				continue
			}
			answers[key] = len(groups)
		} else if previous >= 0 {
			last := &groups[previous]
			if last.first.senderScope == msg.senderScope && !standalone(last.first) && !standalone(msg) &&
				!(isCommand(last.first) && isCommand(msg)) {
				last.items = append(last.items, msg)
				if msg.wake && (!last.first.wake || isCommand(msg) ||
					(!isCommand(last.first) && last.first.attachment != nil && msg.attachment == nil)) {
					last.first = msg
				}
				continue
			}
		}
		if msg.askSession == "" {
			previous = len(groups)
		}
		groups = append(groups, messageGroup{first: msg, items: []liveMessage{msg}})
	}
	return groups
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

func lookupAttachment(ctx context.Context, db *store.Store, roomID, eventID string) (*Attachment, error) {
	entry, ok, err := db.GetRoomEvent(ctx, roomID, eventID)
	if err != nil || !ok || entry.Redacted {
		return nil, err
	}
	return loggedAttachment(entry)
}

func loggedAttachment(entry store.RoomLogEvent) (*Attachment, error) {
	var meta logMetadata
	if err := json.Unmarshal([]byte(entry.MetaJSON), &meta); err != nil {
		return nil, err
	}
	return meta.Attachment, nil
}
