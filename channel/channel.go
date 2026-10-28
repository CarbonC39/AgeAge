package channel

import (
	"ageage/attachment"
	"ageage/config"
	"ageage/conversation"
	"fmt"
	"strings"
	"sync"
)

// IncomingMessage represents a message received from any channel.
type IncomingMessage struct {
	ChannelType  string // "matrix", "telegram", "discord"
	ChannelID    string // Room/Chat/Channel ID
	SenderID     string // User identifier
	SenderName   string // Display name
	Text         string // Message content (mention prefix already stripped)
	Attachments  []attachment.Attachment
	Conversation conversation.Target
	ReplyTo      string // Message ID to reply to (if applicable)
	ThreadID     string // Thread/topic ID within the channel; empty if not in a thread
	IsGroupChat  bool   // True if the message came from a multi-user room (not a DM)
	BotMentioned bool   // True if the bot was @mentioned or the message is a reply to the bot
	// Admitted is called once the runtime has reserved or queued this input.
	// Channels may use it to preserve ingress order without waiting for a run.
	Admitted func()

	// Respond, when set, is called by the handler to send a reply via the
	// correct channel-specific path (e.g. inside a Matrix thread). When nil,
	// the handler returns a plain string which the channel sends via Send().
	Respond func(text string) error
}

// Target returns the normalized conversation target, falling back to legacy
// message fields for callers that construct IncomingMessage directly.
func (m IncomingMessage) Target() conversation.Target {
	t := m.Conversation
	if t.ChannelType == "" {
		t.ChannelType = m.ChannelType
	}
	if t.ChannelID == "" {
		t.ChannelID = m.ChannelID
	}
	if t.ThreadID == "" {
		t.ThreadID = m.ThreadID
	}
	if t.ReplyTo == "" {
		t.ReplyTo = m.ReplyTo
	}
	if t.SenderID == "" {
		t.SenderID = m.SenderID
	}
	if t.SenderName == "" {
		t.SenderName = m.SenderName
	}
	return t
}

// ChannelOptions holds common settings passed to all channel connectors.
type ChannelOptions struct {
	Parallel bool // If true, process messages concurrently
}

// Channel is the interface all IM connectors must implement.
type Channel interface {
	// Name returns the channel type name (e.g., "matrix", "telegram").
	Name() string

	// Start begins listening for incoming messages. Blocking call.
	Start(handler MessageHandler) error

	// Stop gracefully shuts down the channel.
	Stop() error

	// Send sends a message to a specific channel/room.
	// The text is assumed to be Markdown-formatted.
	Send(channelID, text string) error

	// Reply sends a reply to a specific message.
	// The text is assumed to be Markdown-formatted.
	Reply(channelID, replyToID, text string) error
}

// Editable is an optional interface for channels that support message editing.
// Channels that implement this allow todo notifications to be updated in place
// rather than sending a new message on every update_todos call.
type Editable interface {
	// SendMessage sends a message and returns the platform-native message ID.
	SendMessage(channelID, text string) (messageID string, err error)
	// EditMessage replaces the content of a previously sent message.
	EditMessage(channelID, messageID, text string) error
}

// ThreadEditable is an optional interface for channels that support sending
// editable messages inside a thread. Channels that implement this allow todo
// notifications triggered inside a thread to remain anchored to that thread
// (instead of being posted at the room's top level) while still being edited
// in place on subsequent updates.
type ThreadEditable interface {
	// SendMessageInThread sends a message inside a thread and returns the
	// platform-native message ID so the caller can edit it later via
	// Editable.EditMessage. threadRootID is the thread's root event;
	// latestEventID may be used by the channel implementation as the
	// in-reply-to anchor for ordering.
	SendMessageInThread(channelID, threadRootID, latestEventID, text string) (messageID string, err error)
}

// InteractiveChannel is an optional interface for channels that support
// rendering multiple-choice options as interactive elements (e.g. Telegram
// inline keyboard buttons). Channels that don't implement this receive a
// plain numbered text list instead.
type InteractiveChannel interface {
	// SendQuestion sends a question to channelID. If options is non-empty and
	// the channel supports interactive elements, they are rendered as buttons.
	SendQuestion(channelID, question string, options []string) error
}

// TypingIndicator is an optional interface for channels that support sending
// typing notifications to let users know the bot is working.
type TypingIndicator interface {
	SendTyping(channelID string, typing bool) error
}

// ReadReceiptSender is an optional interface for channels that support
// sending read receipts to acknowledge that a message was seen.
type ReadReceiptSender interface {
	SendReadReceipt(channelID, eventID string) error
}

// Reactor is an optional interface for channels that support emoji reactions.
// React returns the platform-native ID of the reaction event so it can be
// removed later via Unreact.
type Reactor interface {
	React(channelID, eventID, emoji string) (string, error)
	Unreact(channelID, reactionEventID string) error
}

// MessageHandler is called when a message is received from a channel.
type MessageHandler func(msg IncomingMessage) string

// Manager manages multiple channel connections.
type Manager struct {
	channels []Channel
	handler  MessageHandler
	mu       sync.Mutex
	running  bool
}

// NewManager creates a new channel manager.
func NewManager(handler MessageHandler) *Manager {
	return &Manager{
		handler: handler,
	}
}

// Register adds a channel to the manager.
func (m *Manager) Register(ch Channel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.channels = append(m.channels, ch)
}

// StartAll starts all registered channels concurrently.
// Blocks until all channels exit or an error occurs.
func (m *Manager) StartAll() error {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return fmt.Errorf("channel manager already running")
	}
	if len(m.channels) == 0 {
		m.mu.Unlock()
		return fmt.Errorf("no channels registered")
	}
	m.running = true
	channels := append([]Channel(nil), m.channels...)
	m.mu.Unlock()

	errCh := make(chan error, len(channels))

	for _, ch := range channels {
		go func(c Channel) {
			fmt.Printf("Starting channel: %s\n", c.Name())
			if err := c.Start(m.handler); err != nil {
				errCh <- fmt.Errorf("channel %s failed: %w", c.Name(), err)
				return
			}
			errCh <- nil
		}(ch)
	}

	// Wait for the first error; stop all channels so remaining goroutines exit.
	err := <-errCh
	m.StopAll()
	return err
}

// StopAll gracefully stops all channels.
func (m *Manager) StopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, ch := range m.channels {
		fmt.Printf("Stopping channel: %s\n", ch.Name())
		ch.Stop()
	}
	m.running = false
}

// ChannelCount returns the number of registered channels.
func (m *Manager) ChannelCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.channels)
}

// Send sends a message to a specific channel ID across all registered channels.
func (m *Manager) Send(channelType, channelID, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, ch := range m.channels {
		if ch.Name() == channelType {
			ch.Send(channelID, text)
		}
	}
}

// SendQuestion sends a question to a specific channel, using interactive
// buttons when the channel supports it. Falls back to a numbered text list.
func (m *Manager) SendQuestion(channelType, channelID, question string, options []string) {
	target := conversation.Target{ChannelType: channelType, ChannelID: channelID}
	if surface, ok := m.SurfaceFor(target); ok {
		_ = surface.Ask(question, options)
	}
}

// SurfaceFor binds a normalized target to its registered connector.
func (m *Manager) SurfaceFor(target conversation.Target) (Surface, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ch := range m.channels {
		if ch.Name() == target.ChannelType {
			return NewSurface(ch, target), true
		}
	}
	return nil, false
}

// SendTo sends a message while preserving thread/topic routing in target.
func (m *Manager) SendTo(target conversation.Target, text string) (conversation.Reference, error) {
	surface, ok := m.SurfaceFor(target)
	if !ok {
		return conversation.Reference{}, fmt.Errorf("channel %q is not registered", target.ChannelType)
	}
	return surface.Send(text)
}

// TrackConversation restores a durable target in connectors that need local
// routing state, such as Discord's thread-parent map.
func (m *Manager) TrackConversation(target conversation.Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ch := range m.channels {
		if ch.Name() == target.ChannelType {
			if tracker, ok := ch.(ConversationTracker); ok {
				tracker.TrackConversation(target)
			}
		}
	}
}

// SenderLabel returns a concise local label for the target's sender.
func SenderLabel(target conversation.Target) string {
	name := strings.TrimSpace(target.SenderName)
	if target.ChannelType == config.ChannelMatrix {
		id := strings.TrimSpace(target.SenderID)
		if name == "" || name == id {
			name = id
			if strings.HasPrefix(name, "@") {
				name = strings.TrimPrefix(name, "@")
				if host := strings.IndexByte(name, ':'); host >= 0 {
					name = name[:host]
				}
			}
		}
	}
	if name == "" {
		name = strings.TrimSpace(target.SenderID)
	}
	if name == "" {
		return "user"
	}
	return name
}
