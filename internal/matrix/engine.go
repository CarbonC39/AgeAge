package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ageage/internal/config"
	"ageage/internal/store"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	syncTimeout     = 30 * time.Second
	cleanupTimeout  = 5 * time.Second
	deliveryTimeout = 20 * time.Second
)

// TurnInput carries an admitted prompt and its staged attachments to the runtime.
type TurnInput struct {
	RoomID, ThreadID, SessionID, SenderID string
	EventID, ReplyToEventID, Text         string
	ReplySender, ReplyBody                string
	Skill, Workflow, Args                 string
	IngestSeq                             int64
	Attachments                           []store.StagedFile
	Progress                              func(ProgressEvent)
}

// TurnOutput is the final runtime reply.
type TurnOutput struct {
	Text string
}

type RuntimeCallbacks interface {
	SubmitTurn(context.Context, TurnInput) (TurnOutput, error)
	StopSession(sessionID string) bool
	SummarizeSession(ctx context.Context, sessionID string) (string, error)
	UndoSession(ctx context.Context, sessionID string) (int, error)
	RetrySession(ctx context.Context, input TurnInput, modifier string) (TurnOutput, error)
	ListCredentials() []string
	Reload(context.Context) ReloadView

	SkillAndWorkflowNames() (skills, workflows []string)
}

type ApprovalCallbacks interface {
	PendingCardThread(room, eventID string) (string, bool)
	ResolveReply(roomID, threadID, sessionID, senderID, replyToEventID, text string) (handled bool, replyMsg string)
}

type AskUserCallbacks interface {
	HasPending(roomID, threadID, sessionID, senderID string) bool
	DeliverAnswer(ctx context.Context, roomID, threadID, sessionID, senderID string, input TurnInput) (handled bool, replyMsg string)
}

// Transport is the Matrix client surface used by the engine. A mautrix.Client implements it.
type Transport interface {
	FullSyncRequest(context.Context, mautrix.ReqSync) (*mautrix.RespSync, error)
	LeaveRoom(context.Context, id.RoomID, ...*mautrix.ReqLeave) (*mautrix.RespLeaveRoom, error)
	JoinRoomByID(context.Context, id.RoomID) (*mautrix.RespJoinRoom, error)
	GetEvent(context.Context, id.RoomID, id.EventID) (*event.Event, error)
	SendMessageEvent(context.Context, id.RoomID, event.Type, any, ...mautrix.ReqSendEvent) (*mautrix.RespSendEvent, error)
	UserTyping(context.Context, id.RoomID, bool, time.Duration) (*mautrix.RespTyping, error)
}

var _ Transport = (*mautrix.Client)(nil)

// EngineOptions supplies the store, configuration, and runtime adapters.
type EngineOptions struct {
	Config      config.MatrixConfig
	Multimodal  config.MultimodalConfig
	AgentName   string
	Store       *store.Store
	Transport   Transport
	Media       *MediaClient
	Runtime     RuntimeCallbacks
	Approvals   ApprovalCallbacks
	AskUser     AskUserCallbacks
	AccountKey  string
	ValidateURL func(context.Context, *url.URL) error
	Logger      *slog.Logger
}

type roomState struct {
	Name         string                `json:"name,omitempty"`
	Topic        string                `json:"topic,omitempty"`
	Encrypted    bool                  `json:"encrypted,omitempty"`
	AutoJoined   bool                  `json:"auto_joined,omitempty"`
	JoinPending  bool                  `json:"join_pending,omitempty"`
	Left         bool                  `json:"left,omitempty"`
	JoinedCount  int                   `json:"joined_count"`
	InvitedCount int                   `json:"invited_count"`
	Members      map[string]roomMember `json:"members,omitempty"`
}

type roomMember struct {
	Name       string           `json:"name,omitempty"`
	Membership event.Membership `json:"membership"`
}

// Engine owns sync admission and the Matrix lifetime of each runtime turn.
type Engine struct {
	ctx       context.Context
	cancel    context.CancelFunc
	db        *store.Store
	transport Transport
	media     *MediaClient
	runtime   RuntimeCallbacks
	approvals ApprovalCallbacks
	askUser   AskUserCallbacks
	account   string
	bot       string
	logger    *slog.Logger

	syncing        atomic.Bool
	coalescer      Coalescer
	routeMu        sync.Mutex
	groups         map[groupKey]*messageGroup
	prev           map[string]string
	since          string
	recheckInvites bool
	inviteRetryAt  time.Time

	mu                          sync.Mutex
	closed                      bool
	workers                     sync.WaitGroup
	done                        chan struct{}
	cfg                         config.MatrixConfig
	multimodal                  config.MultimodalConfig
	agentName                   string
	rooms                       map[string]roomState
	lastSync                    time.Time
	nextBatchPresent, connected bool
	slots                       map[scope]*runSlot
	answers                     map[scope]map[*answerTask]struct{}
	typing                      map[string]*typingRoom
	reloadMu                    sync.Mutex
}

// NewEngine restores the saved sync position and prepares the Matrix client.
func NewEngine(ctx context.Context, opts EngineOptions) (*Engine, error) {
	if opts.Store == nil {
		return nil, errors.New("Matrix engine requires a store")
	}
	if opts.Config.UserID == "" {
		return nil, errors.New("Matrix engine requires a bot user ID")
	}
	if opts.Transport == nil {
		client, err := mautrix.NewClient(opts.Config.Homeserver, id.UserID(opts.Config.UserID), opts.Config.AccessToken)
		if err != nil {
			return nil, fmt.Errorf("create Matrix client: %w", err)
		}
		client.DefaultHTTPRetries = 2
		opts.Transport = client
	}
	if opts.Media == nil {
		if client, ok := opts.Transport.(*mautrix.Client); ok {
			opts.Media = &MediaClient{Client: client, ValidateURL: opts.ValidateURL}
		}
	}
	if opts.Media != nil && opts.Media.ValidateURL == nil && opts.ValidateURL != nil {
		// Keep the engine hook local to this engine when a media client is shared.
		opts.Media = &MediaClient{Client: opts.Media.Client, externalTransport: opts.Media.externalTransport, ValidateURL: opts.ValidateURL}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.AccountKey == "" {
		opts.AccountKey = opts.Config.UserID
	}
	since, prev, metadata, err := opts.Store.GetSyncState(ctx, opts.AccountKey)
	if err != nil {
		return nil, fmt.Errorf("restore Matrix sync state: %w", err)
	}
	rooms := make(map[string]roomState, len(metadata))
	for roomID, data := range metadata {
		var state roomState
		if data != "" {
			if err := json.Unmarshal([]byte(data), &state); err != nil {
				return nil, fmt.Errorf("restore Matrix room %q: %w", roomID, err)
			}
		}
		rooms[roomID] = state
	}
	lifetime, cancel := context.WithCancel(ctx)
	engine := &Engine{
		ctx: lifetime, cancel: cancel, db: opts.Store, transport: opts.Transport, media: opts.Media,
		runtime: opts.Runtime, approvals: opts.Approvals, askUser: opts.AskUser,
		account: opts.AccountKey, bot: opts.Config.UserID, logger: opts.Logger, since: since, recheckInvites: since != "",
		prev: prev, rooms: rooms, nextBatchPresent: since != "", done: make(chan struct{}),
		slots: make(map[scope]*runSlot), answers: make(map[scope]map[*answerTask]struct{}),
		typing: make(map[string]*typingRoom),
	}
	engine.agentName = strings.TrimSpace(opts.AgentName)
	engine.UpdateConfig(opts.Config, opts.Multimodal)
	return engine, nil
}

// SetAgentName updates the preferred name displayed by !status after a reload.
func (e *Engine) SetAgentName(name string) {
	e.mu.Lock()
	e.agentName = strings.TrimSpace(name)
	e.mu.Unlock()
}

// UpdateConfig publishes the current admission and attachment policy after a reload.
func (e *Engine) UpdateConfig(cfg config.MatrixConfig, multimodal config.MultimodalConfig) {
	cfg.Rooms = slices.Clone(cfg.Rooms)
	cfg.AdminUsers = slices.Clone(cfg.AdminUsers)
	cfg.TriggerUsers = slices.Clone(cfg.TriggerUsers)
	cfg.ObserveUsers = slices.Clone(cfg.ObserveUsers)
	if cfg.ApproverUsers == nil {
		cfg.ApproverUsers = slices.Clone(cfg.AdminUsers)
	} else {
		cfg.ApproverUsers = slices.Clone(cfg.ApproverUsers)
	}
	e.mu.Lock()
	e.cfg = cfg
	e.multimodal = multimodal
	e.mu.Unlock()
}

func (e *Engine) begin(ctx context.Context) (context.Context, func(), error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.ctx.Err() != nil {
		return nil, nil, errors.New("Matrix engine is closed")
	}
	e.workers.Add(1)
	workCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.ctx, cancel)
	return workCtx, func() { stop(); cancel(); e.workers.Done() }, nil
}

// Run continuously long-polls the homeserver until its context or the engine closes.
func (e *Engine) Run(ctx context.Context) error {
	if !e.syncing.CompareAndSwap(false, true) {
		return errors.New("Matrix sync is already running")
	}
	defer e.syncing.Store(false)
	ctx, finish, err := e.begin(ctx)
	if err != nil {
		return err
	}
	defer finish()
	delay := time.Second
	for ctx.Err() == nil {
		if err := e.syncOnce(ctx, syncTimeout); err != nil && ctx.Err() == nil {
			e.mu.Lock()
			e.connected = false
			e.mu.Unlock()
			e.logger.Warn("Matrix sync failed", "error", err)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			delay = min(2*delay, 30*time.Second)
		} else {
			delay = time.Second
		}
	}
	return nil
}

// SyncOnce handles one sync response. Runtime turns continue independently of the request.
func (e *Engine) SyncOnce(ctx context.Context) error {
	if !e.syncing.CompareAndSwap(false, true) {
		return errors.New("Matrix sync is already running")
	}
	defer e.syncing.Store(false)
	ctx, finish, err := e.begin(ctx)
	if err != nil {
		return err
	}
	defer finish()
	return e.syncOnce(ctx, 0)
}

// Close stops sync and waits for active work and typing cleanup within ctx.
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		e.cancel()
		go func() {
			e.workers.Wait()
			e.routeMu.Lock()
			for key := range e.groups {
				e.discardGroup(key, "shutdown")
			}
			e.coalescer.close()
			e.routeMu.Unlock()
			close(e.done)
		}()
	}
	e.mu.Unlock()
	select {
	case <-e.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EncryptedRoomsBlocked returns the room IDs for daemon status reporting.
func (e *Engine) EncryptedRoomsBlocked() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var rooms []string
	for roomID, room := range e.rooms {
		if room.Encrypted {
			rooms = append(rooms, roomID)
		}
	}
	slices.Sort(rooms)
	return rooms
}

func roomAllowed(cfg config.MatrixConfig, roomID string, room roomState) bool {
	return !room.Left && (slices.Contains(cfg.Rooms, roomID) || (cfg.AutoJoin && room.AutoJoined))
}

func (e *Engine) configSnapshot() config.MatrixConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

func (e *Engine) syncOnce(ctx context.Context, timeout time.Duration) error {
	e.coalescer.expire(time.Now())
	// Incremental sync omits unchanged pending invitations. On restart or a
	// failed rejection, inspect current invites without replaying any timeline.
	var pending *mautrix.RespSync
	if e.recheckInvites && !time.Now().Before(e.inviteRetryAt) {
		const filter = `{"presence":{"types":[]},"account_data":{"types":[]},"room":{"timeline":{"limit":0},"state":{"types":["m.room.member"],"lazy_load_members":true},"ephemeral":{"types":[]},"account_data":{"types":[]}}}`
		var err error
		pending, err = e.transport.FullSyncRequest(ctx, mautrix.ReqSync{FilterID: filter})
		if err != nil {
			pending = nil
			e.logger.Warn("Matrix invite check failed", "error", err)
		}
		e.inviteRetryAt = time.Now().Add(time.Minute)
		if pending != nil {
			timeout = 0
		}
	}
	response, err := e.transport.FullSyncRequest(ctx, mautrix.ReqSync{Since: e.since, Timeout: int(timeout.Milliseconds())})
	if err != nil {
		return fmt.Errorf("request Matrix sync: %w", err)
	}
	if response == nil || response.NextBatch == "" {
		return errors.New("Matrix sync response has no next_batch token")
	}

	now := time.Now()
	initial := e.since == ""
	cfg := e.configSnapshot()
	updates := make(map[string]roomState)
	metadata, prev := make(map[string]string), make(map[string]string)
	var logEvents []store.RoomLogEvent
	var mutations []store.RoomLogMutation
	live := make(map[string]liveMessage)

	for roomID, joined := range response.Rooms.Join {
		if joined == nil {
			continue
		}
		room := string(roomID)
		state := e.room(room)
		state.Left = false
		if state.JoinPending {
			state.AutoJoined, state.JoinPending = true, false
		}
		if !roomAllowed(cfg, room, state) {
			continue
		}
		state.Members = maps.Clone(state.Members)
		state.apply(joined.State.Events)
		state.apply(joined.Timeline.Events)
		if joined.StateAfter != nil {
			state.apply(joined.StateAfter.Events)
		}
		if count := joined.Summary.JoinedMemberCount; count != nil {
			state.JoinedCount = *count
		}
		if count := joined.Summary.InvitedMemberCount; count != nil {
			state.InvitedCount = *count
		}
		updates[room] = state
		if e.prev[room] == "" && joined.Timeline.PrevBatch != "" {
			prev[room] = joined.Timeline.PrevBatch
		}
		if state.Encrypted {
			continue
		}
		for _, evt := range joined.Timeline.Events {
			entry, msg, mutation := e.ingest(cfg, room, state, evt)
			if mutation.EventID != "" {
				mutations = append(mutations, mutation)
			}
			if entry.EventID != "" {
				logEvents = append(logEvents, entry)
				if !initial && msg.eventID != "" {
					live[msg.eventID] = msg
				}
			}
		}
	}
	for roomID := range response.Rooms.Leave {
		room := string(roomID)
		state := e.room(room)
		state.Left, state.AutoJoined, state.JoinPending = true, false, false
		updates[room] = state
	}
	invites := e.prepareInvites(cfg, response, updates)
	if pending != nil {
		for room, invite := range pending.Rooms.Invite {
			if response.Rooms.Join[room] != nil || response.Rooms.Leave[room] != nil || response.Rooms.Invite[room] != nil {
				continue
			}
			if sender := e.inviter(invite); sender != "" && !trustedInviter(cfg, sender) {
				invites = append(invites, roomInvite{string(room), sender, false})
			}
		}
	}
	for roomID, state := range updates {
		data, err := json.Marshal(state)
		if err != nil {
			return fmt.Errorf("encode Matrix room state: %w", err)
		}
		metadata[roomID] = string(data)
	}
	inserted, err := e.db.CommitSyncBatch(ctx, e.account, response.NextBatch, prev, metadata, logEvents, mutations...)
	if err != nil {
		return fmt.Errorf("commit Matrix sync batch: %w", err)
	}
	if pending != nil {
		e.recheckInvites = false
	}
	e.since = response.NextBatch
	maps.Copy(e.prev, prev)
	e.routeMu.Lock()
	e.publishRoomState(updates, now)
	for key := range e.groups {
		if state := updates[key.room]; state.Left || state.Encrypted {
			e.discardGroup(key, "room unavailable")
		}
	}

	e.coalescer.expire(now)
	for _, mutation := range mutations {
		if mutation.Redact {
			e.redactBuffered(mutation.RoomID, mutation.TargetID)
		}
	}
	messages := make([]liveMessage, 0, len(inserted))
	for _, entry := range inserted {
		msg := live[entry.EventID]
		if entry.Redacted || msg.eventID == "" {
			messages = append(messages, liveMessage{})
			continue
		}
		msg.ingestSeq = entry.IngestSeq
		msg.originTS = entry.OriginTS
		messages = append(messages, msg)
	}
	if !initial {
		e.dispatch(ctx, now, messages)
	}
	e.routeMu.Unlock()
	for _, invite := range invites {
		cfg := e.configSnapshot()
		if ctx.Err() != nil {
			break
		}
		if !trustedInviter(cfg, invite.sender) {
			if _, err := e.transport.LeaveRoom(ctx, id.RoomID(invite.room)); err != nil {
				e.recheckInvites = true
				e.logger.Warn("Matrix invite rejection failed", "room_id", invite.room, "error", err)
			}
			continue
		}
		if !cfg.AutoJoin || !invite.join {
			continue
		}
		if _, err := e.transport.JoinRoomByID(ctx, id.RoomID(invite.room)); err != nil {
			e.logger.Warn("Matrix room join failed", "room_id", invite.room, "error", err)
		}
	}
	return nil
}

type roomInvite struct {
	room, sender string
	join         bool
}

func trustedInviter(cfg config.MatrixConfig, sender string) bool {
	return slices.Contains(cfg.AdminUsers, sender) || slices.Contains(cfg.TriggerUsers, sender)
}

func (e *Engine) inviter(invite *mautrix.SyncInvitedRoom) string {
	if invite == nil {
		return ""
	}
	for _, evt := range invite.State.Events {
		if evt == nil || evt.StateKey == nil || *evt.StateKey != e.bot || evt.Type.Type != event.StateMember.Type {
			continue
		}
		if content, ok := parsed(evt).(*event.MemberEventContent); ok && content.Membership == event.MembershipInvite {
			return string(evt.Sender)
		}
	}
	return ""
}

func (e *Engine) prepareInvites(cfg config.MatrixConfig, response *mautrix.RespSync, updates map[string]roomState) []roomInvite {
	var invites []roomInvite
	for roomID, invite := range response.Rooms.Invite {
		inviter := e.inviter(invite)
		if inviter == "" || response.Rooms.Join[roomID] != nil {
			continue
		}
		if !trustedInviter(cfg, inviter) {
			invites = append(invites, roomInvite{string(roomID), inviter, false})
			continue
		}
		if !cfg.AutoJoin {
			continue
		}
		state := e.room(string(roomID))
		state.Members = maps.Clone(state.Members)
		state.apply(invite.State.Events)
		state.JoinPending = !state.Encrypted
		updates[string(roomID)] = state
		if state.JoinPending {
			invites = append(invites, roomInvite{string(roomID), inviter, true})
		}
	}
	return invites
}

func (e *Engine) room(roomID string) roomState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rooms[roomID]
}

func (e *Engine) publishRoomState(updates map[string]roomState, now time.Time) {
	e.mu.Lock()
	var blocked []string
	var stopped []string
	for roomID, state := range updates {
		previous := e.rooms[roomID]
		e.rooms[roomID] = state
		if !previous.Encrypted && state.Encrypted {
			blocked = append(blocked, roomID)
		}
		if state.Encrypted || state.Left {
			e.coalescer.forgetRoom(roomID)
			if typing := e.typing[roomID]; typing != nil {
				typing.cancel()
			}
			for key, slot := range e.slots {
				if key.room == roomID {
					slot.cancel()
					slot.queue = nil
					if slot.sessionID != "" {
						stopped = append(stopped, slot.sessionID)
					}
				}
			}
			for key, tasks := range e.answers {
				if key.room == roomID {
					for task := range tasks {
						task.cancel()
					}
				}
			}
		}
	}
	e.lastSync = now
	e.nextBatchPresent = e.since != ""
	e.connected = true
	e.mu.Unlock()
	for _, roomID := range blocked {
		e.logger.Warn("Matrix room encryption detected; business messages are blocked", "room_id", roomID)
	}
	if e.runtime != nil {
		for _, sessionID := range stopped {
			e.runtime.StopSession(sessionID)
		}
	}
}

func parsed(evt *event.Event) any {
	if evt.Content.Parsed == nil {
		typ := evt.Type
		if evt.StateKey != nil {
			typ.Class = event.StateEventType
		} else {
			typ.Class = event.MessageEventType
		}
		if err := evt.Content.ParseRaw(typ); err != nil {
			return nil
		}
	}
	return evt.Content.Parsed
}

func (s *roomState) apply(events []*event.Event) {
	for _, evt := range events {
		if evt == nil {
			continue
		}
		if evt.StateKey == nil || evt.Unsigned.RedactedBecause != nil {
			continue
		}
		if *evt.StateKey == "" && evt.Type.Type == event.StateEncryption.Type {
			s.Encrypted = true
			continue
		}
		switch content := parsed(evt).(type) {
		case *event.RoomNameEventContent:
			s.Name = content.Name
		case *event.TopicEventContent:
			s.Topic = content.Topic
		case *event.MemberEventContent:
			memberID := *evt.StateKey
			last := s.Members[memberID].Membership
			if last != content.Membership {
				switch last {
				case event.MembershipJoin:
					s.JoinedCount = max(0, s.JoinedCount-1)
				case event.MembershipInvite:
					s.InvitedCount = max(0, s.InvitedCount-1)
				}
				switch content.Membership {
				case event.MembershipJoin:
					s.JoinedCount++
				case event.MembershipInvite:
					s.InvitedCount++
				}
			}
			if s.Members == nil {
				s.Members = make(map[string]roomMember)
			}
			s.Members[memberID] = roomMember{Name: content.Displayname, Membership: content.Membership}
		}
	}
}

func (e *Engine) trustRole(cfg config.MatrixConfig, sender string) string {
	switch {
	case sender == e.bot:
		return "bot"
	case slices.Contains(cfg.AdminUsers, sender):
		return "admin"
	case slices.Contains(cfg.TriggerUsers, sender):
		return "trigger"
	case slices.Contains(cfg.ObserveUsers, sender), slices.Contains(cfg.ApproverUsers, sender):
		return "observed"
	default:
		return ""
	}
}

func (e *Engine) ingest(cfg config.MatrixConfig, roomID string, state roomState, evt *event.Event) (store.RoomLogEvent, liveMessage, store.RoomLogMutation) {
	var entry store.RoomLogEvent
	var msg liveMessage
	var mutation store.RoomLogMutation
	if evt == nil || evt.ID == "" {
		return entry, msg, mutation
	}
	sender, eventID := string(evt.Sender), string(evt.ID)
	if evt.Type.Type == event.EventRedaction.Type {
		target := evt.Redacts
		if content, ok := parsed(evt).(*event.RedactionEventContent); ok && content.Redacts != "" {
			target = content.Redacts
		}
		if target != "" {
			mutation = store.RoomLogMutation{EventID: eventID, RoomID: roomID, TargetID: string(target), Redact: true}
		}
		return entry, msg, mutation
	}
	role := e.trustRole(cfg, sender)
	if evt.Type.Type == event.EventReaction.Type && e.approvals != nil && sender != e.bot && evt.Unsigned.RedactedBecause == nil && slices.Contains(cfg.ApproverUsers, sender) {
		reaction, ok := parsed(evt).(*event.ReactionEventContent)
		if !ok {
			return entry, msg, mutation
		}
		target := string(reaction.RelatesTo.GetAnnotationID())
		emoji := reaction.RelatesTo.GetAnnotationKey()
		answer := map[string]string{"✅": "y", "❌": "n"}[strings.TrimSuffix(emoji, "\ufe0f")]
		if target == "" || answer == "" {
			return entry, msg, mutation
		}
		thread, ok := e.approvals.PendingCardThread(roomID, target)
		if !ok {
			return entry, msg, mutation
		}
		// Commit the annotation with the sync token for replay and redaction handling.
		entry = store.RoomLogEvent{EventID: eventID, RoomID: roomID, ThreadID: thread, SenderID: sender, TrustRole: role, Body: emoji, OriginTS: evt.Timestamp}
		msg = liveMessage{senderScope: senderScope{scope{roomID, thread}, sender}, eventID: eventID, replyTo: target, text: answer, reaction: true}
		return entry, msg, mutation
	}
	if evt.Type.Type != event.EventMessage.Type || role == "" {
		return entry, msg, mutation
	}
	content, ok := parsed(evt).(*event.MessageEventContent)
	if !ok {
		return entry, msg, mutation
	}
	if evt.Unsigned.RedactedBecause == nil && content.RelatesTo.GetReplaceID() != "" {
		if content.NewContent != nil {
			mutation = store.RoomLogMutation{EventID: eventID, RoomID: roomID, SenderID: sender,
				TargetID: string(content.RelatesTo.GetReplaceID()), Body: content.NewContent.Body}
			if attachment := attachmentFromContent(mutation.TargetID, content.NewContent); attachment != nil {
				meta, _ := json.Marshal(logMetadata{Attachment: attachment})
				mutation.MetaJSON = string(meta)
			}
		}
		return entry, msg, mutation
	}
	switch content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgImage, event.MsgFile, event.MsgAudio, event.MsgVideo:
	default:
		if evt.Unsigned.RedactedBecause == nil {
			return entry, msg, mutation
		}
	}
	normalized := *content
	if content.RelatesTo.GetReplyTo() != "" {
		normalized.Body = event.TrimReplyFallbackText(content.Body)
		normalized.FormattedBody = event.TrimReplyFallbackHTML(content.FormattedBody)
	}
	threadID, replyTo := string(content.RelatesTo.GetThreadParent()), ""
	if content.RelatesTo != nil && !content.RelatesTo.IsFallingBack &&
		(content.RelatesTo.InReplyTo == nil || content.RelatesTo.InReplyTo.UnstableRoomID == "") {
		replyTo = string(content.RelatesTo.GetReplyTo())
	}
	attachment := attachmentFromContent(eventID, &normalized)
	meta, _ := json.Marshal(logMetadata{Attachment: attachment})
	entry = store.RoomLogEvent{
		EventID: eventID, RoomID: roomID, ThreadID: threadID, SenderID: sender, SenderName: state.Members[sender].Name,
		TrustRole: role, Body: normalized.Body, MetaJSON: string(meta), OriginTS: evt.Timestamp,
		Redacted: evt.Unsigned.RedactedBecause != nil,
	}
	if sender != e.bot && !entry.Redacted {
		text := normalized.Body
		if attachment != nil && (normalized.FileName == "" || normalized.FileName == text) {
			text = ""
		}
		if attachment == nil && normalized.MsgType != event.MsgText && normalized.MsgType != event.MsgNotice {
			return entry, msg, mutation
		}
		direct := state.JoinedCount == 2 && state.InvitedCount == 0 &&
			(state.Members[sender].Membership == event.MembershipJoin || state.Members[sender].Membership == "")
		msg = liveMessage{
			senderScope: senderScope{scope{roomID, threadID}, sender}, eventID: eventID, replyTo: replyTo,
			text: text, msg: &normalized, attachment: attachment, direct: direct,
		}
	}
	return entry, msg, mutation
}

type SyncStatus struct {
	LastSyncAt                   time.Time
	Connected, NextBatchPresent  bool
	PendingEvents, BacklogEvents int
}

func (e *Engine) SyncStatus() SyncStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	status := SyncStatus{LastSyncAt: e.lastSync, Connected: e.connected && !e.closed, NextBatchPresent: e.nextBatchPresent}
	for _, slot := range e.slots {
		status.BacklogEvents += len(slot.queue)
	}
	for _, tasks := range e.answers {
		status.PendingEvents += len(tasks)
	}
	return status
}
