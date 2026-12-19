package matrix

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"ageage/internal/store"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type typingRoom struct {
	cancel context.CancelFunc
	done   chan struct{}
	users  int
}

func (e *Engine) roomReadyLocked(roomID string) bool {
	room := e.rooms[roomID]
	return roomAllowed(e.cfg, roomID, room) && !room.Encrypted
}

func (e *Engine) checkRoom(ctx context.Context, roomID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rooms[roomID].Encrypted {
		return errors.New("Matrix room is encrypted")
	}
	if !e.roomReadyLocked(roomID) {
		return errors.New("Matrix room is outside the configured scope")
	}
	return nil
}

func transactionID(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	return fmt.Sprintf("ageage-%x", h.Sum(nil)[:16])
}

func (e *Engine) send(ctx context.Context, roomID string, typ event.Type, txn string, payload any) (string, error) {
	if err := e.checkRoom(ctx, roomID); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()
	res, err := e.transport.SendMessageEvent(ctx, id.RoomID(roomID), typ, payload, mautrix.ReqSendEvent{
		TransactionID: txn, DontEncrypt: true,
	})
	if err != nil {
		return "", err
	}
	if res == nil || res.EventID == "" {
		return "", errors.New("Matrix send response has no event ID")
	}
	return string(res.EventID), nil
}

func formattedPayload(msg FormattedMessage, msgType, threadID, replyToID string) map[string]any {
	payload := map[string]any{"body": msg.Body, "msgtype": msgType}
	if msg.HTML != "" {
		payload["format"], payload["formatted_body"] = htmlFormat, msg.HTML
	}
	if relation := buildRelatesTo(threadID, replyToID); relation != nil {
		payload["m.relates_to"] = relation
	}
	return payload
}

// SendFormatted delivers an already formatted approval, question, or notification.
// The delivery key should stay the same across retries of the same message.
func (e *Engine) SendFormatted(ctx context.Context, roomID, threadID, replyToID, deliveryKey string, msg FormattedMessage) (string, error) {
	ctx, finish, err := e.begin(ctx)
	if err != nil {
		return "", err
	}
	defer finish()
	if deliveryKey == "" {
		return "", errors.New("formatted Matrix messages require a delivery key")
	}
	return e.send(ctx, roomID, event.EventMessage, transactionID(roomID, threadID, "formatted", deliveryKey),
		formattedPayload(msg, string(event.MsgText), threadID, replyToID))
}

func (e *Engine) reply(ctx context.Context, input TurnInput, kind string, message FormattedMessage) {
	if message.Body == "" {
		return
	}
	if kind == "final" {
		message.Body = ConvertLatex(message.Body)
	}
	chunks := SplitMessageBytes(message.Body, DefaultMaxMessageBytes)
	for i, chunk := range chunks {
		rich := message.HTML
		if kind == "final" || len(chunks) != 1 {
			rich = MarkdownToHTML(chunk)
		}
		payload := formattedPayload(FormattedMessage{Body: chunk, HTML: rich}, string(event.MsgText), input.ThreadID, input.EventID)
		txn := transactionID(input.RoomID, input.EventID, kind, strconv.Itoa(i))
		if _, err := e.send(ctx, input.RoomID, event.EventMessage, txn, payload); err != nil {
			if ctx.Err() == nil {
				e.logger.Warn("Matrix reply delivery failed", "room_id", input.RoomID, "event_id", input.EventID, "error", err)
			}
			return
		}
	}
}

func (e *Engine) runTurn(slot *runSlot, job turnJob) {
	ctx := slot.ctx
	input := job.input
	if e.runtime == nil {
		e.reply(ctx, input, "final", FormattedMessage{Body: "The runtime is unavailable."})
		return
	}
	var session store.Session
	var err error
	if job.command.Name == "retry" {
		session, err = e.activeSession(ctx, scope{input.RoomID, input.ThreadID})
		if err == nil && session.ID == "" {
			e.reply(ctx, input, "final", FormattedMessage{Body: "No active session to retry."})
			return
		}
	} else {
		session, err = e.db.GetOrCreateActiveSession(ctx, input.RoomID, input.ThreadID)
	}
	if err != nil {
		e.commandReply(ctx, input, FormattedMessage{}, err)
		return
	}
	input.SessionID = session.ID
	e.mu.Lock()
	slot.sessionID = session.ID
	e.mu.Unlock()
	release, err := e.stageInput(ctx, &input, session, job.attachments)
	defer release()
	if err != nil {
		e.commandReply(ctx, input, FormattedMessage{}, err)
		return
	}
	if err := e.checkRoom(ctx, input.RoomID); err != nil {
		return
	}

	cardCtx, cancelCard := context.WithCancel(ctx)
	card := e.progressCard(cardCtx, input)
	input.Progress = card.Record
	card.Record(ProgressEvent{Kind: ProgressPhase, Label: "Working..."})
	stopTyping := e.startTyping(input.RoomID)
	stopReaction := e.pendingReaction(ctx, input)

	var output TurnOutput
	if job.command.Name == "retry" {
		output, err = e.runtime.RetrySession(ctx, input, job.command.Args)
	} else {
		output, err = e.runtime.SubmitTurn(ctx, input)
	}

	cancelCard()
	stopTyping()
	summary := "Done"
	switch {
	case ctx.Err() != nil:
		summary = "Cancelled"
	case err != nil:
		summary = "Failed"
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	stopReaction()
	card.Finish(cleanup, summary)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		e.commandReply(ctx, input, FormattedMessage{}, err)
		return
	}
	e.reply(ctx, input, "final", FormattedMessage{Body: output.Text})
}

// loadReply resolves only the explicitly referenced message. Remote text is
// untrusted context, never an ingested event, command or downloadable attachment.
func (e *Engine) loadReply(ctx context.Context, input *TurnInput, session store.Session) (*Attachment, error) {
	target := input.ReplyToEventID
	sameThread := func(thread string) bool {
		return thread == input.ThreadID || (target == input.ThreadID && thread == "")
	}
	entry, found, err := e.db.GetRoomEvent(ctx, input.RoomID, target)
	if err != nil {
		return nil, err
	}
	if found {
		if entry.Redacted || entry.IngestSeq <= session.ClearedAfterIngestSeq || !sameThread(entry.ThreadID) {
			return nil, nil
		}
		input.ReplySender, input.ReplyBody = entry.SenderID, entry.Body
		return loggedAttachment(entry)
	}
	if err := e.checkRoom(ctx, input.RoomID); err != nil {
		return nil, err
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	evt, err := e.transport.GetEvent(lookup, id.RoomID(input.RoomID), id.EventID(target))
	if err != nil {
		e.logger.Warn("Matrix reply unavailable", "room_id", input.RoomID, "error", err)
		return nil, nil
	}
	if evt == nil || string(evt.ID) != target || (evt.RoomID != "" && string(evt.RoomID) != input.RoomID) ||
		evt.Sender == "" || evt.Type.Type != event.EventMessage.Type || evt.Unsigned.RedactedBecause != nil {
		return nil, nil
	}
	if err := e.checkRoom(ctx, input.RoomID); err != nil {
		return nil, err
	}
	// Never backfill pruned, previously logged messages across a clear.
	if session.ClearedAfterIngestSeq > 0 && e.trustRole(e.configSnapshot(), string(evt.Sender)) != "" {
		return nil, nil
	}
	content, ok := parsed(evt).(*event.MessageEventContent)
	if !ok || (content.MsgType != event.MsgText && content.MsgType != event.MsgNotice && content.MsgType != event.MsgEmote) ||
		content.RelatesTo.GetReplaceID() != "" || !sameThread(string(content.RelatesTo.GetThreadParent())) {
		return nil, nil
	}
	input.ReplySender, input.ReplyBody = string(evt.Sender), content.Body
	if content.RelatesTo.GetReplyTo() != "" {
		input.ReplyBody = event.TrimReplyFallbackText(input.ReplyBody)
	}
	return nil, nil
}

func (e *Engine) stageInput(ctx context.Context, input *TurnInput, session store.Session, attachments []Attachment) (func(), error) {
	var refs []string
	release := func() {
		for _, ref := range refs {
			e.db.Unpin(ref)
		}
	}
	if input.ReplyToEventID != "" {
		attachment, err := e.loadReply(ctx, input, session)
		if err != nil {
			return release, err
		}
		if attachment != nil {
			attachments = append(attachments, *attachment)
		}
	}
	e.mu.Lock()
	multimodal := e.multimodal
	e.mu.Unlock()
	limit, available := multimodal.MaxAttachmentBytes, multimodal.MaxTurnAttachmentBytes
	if limit <= 0 {
		limit = 10 << 20
	}
	if available <= 0 {
		available = 40 << 20
	}
	skipped := 0
	var lastLimit error
	seen := make(map[string]bool)
	for _, attachment := range attachments {
		if seen[attachment.EventID] {
			continue
		}
		seen[attachment.EventID] = true
		entry, found, err := e.db.GetRoomEvent(ctx, input.RoomID, attachment.EventID)
		if err != nil {
			return release, err
		}
		if !found || entry.Redacted || entry.IngestSeq <= session.ClearedAfterIngestSeq {
			continue
		}
		cfg := e.configSnapshot()
		if entry.SenderID != e.bot && (!slices.Contains(cfg.TriggerUsers, entry.SenderID) || entry.TrustRole == "observed") {
			continue
		}
		current, err := loggedAttachment(entry)
		if err != nil {
			return release, err
		}
		if current == nil {
			continue
		}
		attachment = *current
		maxBytes := min(limit, available)
		file, err := e.stageAttachment(ctx, input.RoomID, session.ID, attachment, maxBytes)
		if err != nil {
			if errors.Is(err, ErrDownloadTooLarge) || errors.Is(err, store.ErrStagedTooLarge) || errors.Is(err, store.ErrStagedQuota) {
				skipped++
				lastLimit = err
				continue
			}
			return release, err
		}
		refs = append(refs, file.Ref)
		input.Attachments = append(input.Attachments, file)
		available -= file.Bytes
	}
	if skipped > 0 {
		if input.Text == "" && len(input.Attachments) == 0 && input.Skill == "" && input.Workflow == "" && input.Args == "" {
			return release, lastLimit
		}
		e.reply(ctx, *input, "attachment-limit", FormattedMessage{Body: fmt.Sprintf("Skipped %d attachment(s) due to size or storage limits.", skipped)})
	}
	return release, nil
}

func (e *Engine) stageAttachment(ctx context.Context, room, session string, a Attachment, maxBytes int64) (store.StagedFile, error) {
	if maxBytes <= 0 || a.Size > maxBytes {
		return store.StagedFile{}, ErrDownloadTooLarge
	}
	if err := e.checkRoom(ctx, room); err != nil {
		return store.StagedFile{}, err
	}
	if e.media == nil {
		return store.StagedFile{}, errors.New("Matrix media client is unavailable")
	}
	stream, err := e.media.Download(ctx, a.MXCURI, maxBytes)
	if err != nil {
		return store.StagedFile{}, err
	}
	defer stream.Close()
	return e.db.StagePinned(ctx, session, "upload", a.Filename, a.MIME, stream, maxBytes)
}

func (e *Engine) progressCard(ctx context.Context, input TurnInput) *ProgressCard {
	var editNumber uint64
	return NewProgressCard(ctx, ProgressCardConfig{
		Mode: ProgressMode(e.configSnapshot().ProgressCard),
		SendFn: func(ctx context.Context, msgType string, msg FormattedMessage) (string, error) {
			return e.send(ctx, input.RoomID, event.EventMessage, transactionID(input.RoomID, input.EventID, "progress"),
				formattedPayload(msg, msgType, input.ThreadID, input.EventID))
		},
		EditFn: func(ctx context.Context, target, msgType string, msg FormattedMessage) error {
			editNumber++
			txn := transactionID(input.RoomID, input.EventID, "progress-edit", strconv.FormatUint(editNumber, 10))
			_, err := e.send(ctx, input.RoomID, event.EventMessage, txn, BuildEditPayloadFromFormatted(msg, target, msgType))
			return err
		},
	})
}

// The sender owns the event ID until redaction, even if progress cleanup
// or the turn finishes before the homeserver acknowledges the reaction.
func (e *Engine) pendingReaction(ctx context.Context, input TurnInput) func() {
	finished := make(chan struct{})
	e.workers.Add(1)
	go func() {
		defer e.workers.Done()
		select {
		case <-finished:
			return
		case <-ctx.Done():
			return
		default:
		}
		content := event.ReactionEventContent{RelatesTo: event.RelatesTo{
			Type: event.RelAnnotation, EventID: id.EventID(input.EventID), Key: "⏳",
		}}
		base := context.WithoutCancel(ctx)
		sendCtx, cancelSend := context.WithTimeout(base, cleanupTimeout)
		eventID, err := e.send(sendCtx, input.RoomID, event.EventReaction, transactionID(input.RoomID, input.EventID, "pending"), content)
		cancelSend()
		if err != nil {
			e.logger.Debug("Matrix pending reaction failed", "room_id", input.RoomID, "error", err)
			return
		}
		select {
		case <-finished:
		case <-ctx.Done():
		}
		cleanup, cancel := context.WithTimeout(base, cleanupTimeout)
		defer cancel()
		if e.checkRoom(cleanup, input.RoomID) != nil {
			return
		}
		_, err = e.transport.RedactEvent(cleanup, id.RoomID(input.RoomID), id.EventID(eventID), mautrix.ReqRedact{TxnID: transactionID(input.RoomID, input.EventID, "pending-clear")})
		if err != nil {
			e.logger.Warn("Matrix reaction cleanup failed", "room_id", input.RoomID, "event_id", eventID, "error", err)
		}
	}()
	return func() { close(finished) }
}

func (e *Engine) startTyping(roomID string) func() {
	e.mu.Lock()
	if e.closed || e.ctx.Err() != nil || !e.roomReadyLocked(roomID) {
		e.mu.Unlock()
		return func() {}
	}
	typing := e.typing[roomID]
	if typing == nil || typing.users == 0 {
		var previous <-chan struct{}
		if typing != nil {
			previous = typing.done
		}
		ctx, cancel := context.WithCancel(e.ctx)
		typing = &typingRoom{cancel: cancel, done: make(chan struct{})}
		e.typing[roomID] = typing
		e.workers.Add(1)
		go e.refreshTyping(ctx, roomID, typing, previous)
	}
	typing.users++
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		typing.users--
		if typing.users == 0 {
			typing.cancel()
		}
		e.mu.Unlock()
	}
}

func (e *Engine) refreshTyping(ctx context.Context, roomID string, typing *typingRoom, previous <-chan struct{}) {
	defer e.workers.Done()
	defer func() {
		e.mu.Lock()
		if e.typing[roomID] == typing {
			delete(e.typing, roomID)
		}
		close(typing.done)
		e.mu.Unlock()
	}()
	if previous != nil {
		select {
		case <-previous:
		case <-ctx.Done():
			return
		}
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	attempted := false
	for e.checkRoom(ctx, roomID) == nil {
		attempted = true
		request, cancel := context.WithTimeout(ctx, cleanupTimeout)
		_, _ = e.transport.UserTyping(request, id.RoomID(roomID), true, 30*time.Second)
		cancel()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	if attempted {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if e.checkRoom(cleanup, roomID) == nil {
			_, _ = e.transport.UserTyping(cleanup, id.RoomID(roomID), false, 0)
		}
	}
}

// SendFile uploads a file and sends its media event in the requested conversation.
func (e *Engine) SendFile(ctx context.Context, roomID, threadID, replyToID, filename, mime string, r io.Reader, size int64, caption string) (string, error) {
	if r == nil {
		return "", errors.New("Matrix file delivery requires a reader")
	}
	ctx, finish, err := e.begin(ctx)
	if err != nil {
		return "", err
	}
	defer finish()
	if err := e.checkRoom(ctx, roomID); err != nil {
		return "", err
	}
	if e.media == nil {
		return "", errors.New("Matrix media client is unavailable")
	}
	if err := e.media.checkUpload(ctx, size); err != nil {
		return "", err
	}
	filename = mediaFilename(filename)
	if mime == "" {
		buffer := bufio.NewReader(r)
		prefix, err := buffer.Peek(int(min(size, 512)))
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		mime = http.DetectContentType(prefix)
		r = buffer
	}
	msgType := event.MsgFile
	info := map[string]any{"size": size, "mimetype": mime}
	switch strings.ToLower(strings.SplitN(mime, "/", 2)[0]) {
	case "audio":
		msgType = event.MsgAudio
	case "video":
		msgType = event.MsgVideo
	case "image":
		msgType = event.MsgImage
		var prefix bytes.Buffer
		dimensions, _, err := image.DecodeConfig(io.TeeReader(io.LimitReader(r, 1<<20), &prefix))
		r = io.MultiReader(&prefix, r)
		if err == nil {
			info["w"], info["h"] = dimensions.Width, dimensions.Height
		}
	}
	if err := e.checkRoom(ctx, roomID); err != nil {
		return "", err
	}
	mxc, err := e.media.Upload(ctx, filename, mime, r, size)
	if err != nil {
		return "", err
	}
	if caption == "" {
		caption = filename
	}
	payload := formattedPayload(FormattedMessage{Body: caption}, string(msgType), threadID, replyToID)
	payload["filename"], payload["url"], payload["info"] = filename, mxc, info
	return e.send(ctx, roomID, event.EventMessage, transactionID(roomID, "file", mxc), payload)
}

// FetchThreadRoot returns a thread root from a trusted room sender.
func (e *Engine) FetchThreadRoot(ctx context.Context, roomID, rootEventID string) (string, error) {
	ctx, finish, err := e.begin(ctx)
	if err != nil {
		return "", err
	}
	defer finish()
	if err := e.checkRoom(ctx, roomID); err != nil {
		return "", err
	}
	allowed := func(sender string) bool {
		cfg := e.configSnapshot()
		return sender == e.bot || slices.Contains(cfg.AdminUsers, sender) || slices.Contains(cfg.TriggerUsers, sender) || slices.Contains(cfg.ObserveUsers, sender)
	}
	entry, found, err := e.db.GetRoomEvent(ctx, roomID, rootEventID)
	if err != nil {
		return "", err
	}
	if found {
		if entry.Redacted || !allowed(entry.SenderID) {
			return "", errors.New("Matrix thread root is unavailable for observation")
		}
		return entry.Body, nil
	}
	evt, err := e.transport.GetEvent(ctx, id.RoomID(roomID), id.EventID(rootEventID))
	if err != nil {
		return "", fmt.Errorf("fetch Matrix thread root: %w", err)
	}
	if err := e.checkRoom(ctx, roomID); err != nil {
		return "", err
	}
	if evt == nil || evt.Unsigned.RedactedBecause != nil || (evt.RoomID != "" && string(evt.RoomID) != roomID) ||
		!allowed(string(evt.Sender)) {
		return "", errors.New("Matrix thread root is unavailable for observation")
	}
	content, ok := parsed(evt).(*event.MessageEventContent)
	if !ok {
		return "", errors.New("Matrix thread root does not contain a message")
	}
	return content.Body, nil
}
