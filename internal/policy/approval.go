package policy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ApprovalRequest struct {
	RequestID, RoomID, ThreadID, SessionID, RunID, ApproverID string
	PolicyVersion, Tool, ActionLabel, CanonicalScope          string
	ArgsHash, Summary                                         string
	AllowAlways                                               bool
	CreatedAt                                                 time.Time
	// ActionKey is namespaced by tool for session grants.
	ActionKey string
}

type ApprovalReply struct {
	RoomID, ThreadID, SessionID, SenderID string
	ReplyToEventID, Body                  string
}

type grantKey struct {
	approver, room, thread, session, version, tool, action, scope string
}

func (r ApprovalRequest) grantKey() grantKey {
	return grantKey{r.ApproverID, r.RoomID, r.ThreadID, r.SessionID, r.PolicyVersion, r.Tool, r.ActionKey, r.CanonicalScope}
}

type pendingApproval struct {
	request  ApprovalRequest
	eventID  string
	done     chan struct{}
	answer   string
	resolver string
}

type ApprovalManager struct {
	mu      sync.Mutex
	users   map[string]bool
	pending map[string]*pendingApproval
	events  map[string]string
	grants  map[grantKey]struct{}
}

func NewApprovalManager(approverUsers []string) *ApprovalManager {
	m := &ApprovalManager{
		pending: make(map[string]*pendingApproval),
		events:  make(map[string]string),
		grants:  make(map[grantKey]struct{}),
	}
	m.SetApproverUsers(approverUsers)
	return m
}

// SetApproverUsers applies the live allowlist and revokes removed users' grants.
func (m *ApprovalManager) SetApproverUsers(approverUsers []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.users = make(map[string]bool, len(approverUsers))
	for _, user := range approverUsers {
		if user != "" {
			m.users[user] = true
		}
	}
	for id, pending := range m.pending {
		if len(m.users) == 0 || (pending.request.ApproverID != "" && !m.users[pending.request.ApproverID]) || (pending.resolver != "" && !m.users[pending.resolver]) {
			m.revoke(id)
		}
	}
	maps.DeleteFunc(m.grants, func(key grantKey, _ struct{}) bool { return !m.users[key.approver] })
}

// Register binds the approval request and assigns a card ID. BindEvent publishes
// the Matrix event ID after the card is sent.
func (m *ApprovalManager) Register(req ApprovalRequest) (ApprovalRequest, error) {
	return m.register(req, nil)
}

func (m *ApprovalManager) register(req ApprovalRequest, isCurrent func() bool) (ApprovalRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if isCurrent != nil && !isCurrent() {
		return ApprovalRequest{}, failure(ApprovalDenied, "Policy changed before approval.")
	}
	if len(m.users) == 0 || (req.ApproverID != "" && !m.users[req.ApproverID]) {
		return ApprovalRequest{}, failure(ApprovalDenied, "The designated approver is unauthorized.")
	}
	if req.RoomID == "" || req.SessionID == "" || req.RunID == "" || req.PolicyVersion == "" ||
		req.ArgsHash == "" || req.Tool == "" {
		return ApprovalRequest{}, failure(ApprovalDenied, "Approval request is missing binding information.")
	}
	// Avoid reusing predictable short IDs across daemon restarts.
	for {
		var id [8]byte
		rand.Read(id[:])
		req.RequestID = fmt.Sprintf("#%X", id)
		if m.pending[req.RequestID] == nil {
			break
		}
	}
	req.CreatedAt = time.Now()
	req.AllowAlways = req.AllowAlways && req.Tool != "bash" && req.ActionKey != "" && req.CanonicalScope != ""
	m.pending[req.RequestID] = &pendingApproval{request: req, done: make(chan struct{})}
	return req, nil
}

func (m *ApprovalManager) BindEvent(req ApprovalRequest, eventID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pending[req.RequestID]
	if p == nil || p.request != req || eventID == "" || p.eventID != "" || m.events[eventID] != "" {
		return failure(ApprovalDenied, "Could not bind the approval card to its event.")
	}
	p.eventID = eventID
	m.events[eventID] = req.RequestID
	return nil
}

// Resolve records one reply. Await consumes the decision against the original binding.
func (m *ApprovalManager) Resolve(reply ApprovalReply) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.users[reply.SenderID] {
		return failure(ApprovalDenied, "Only authorized approvers may answer approval requests.")
	}
	answer, shortID := approvalAnswer(reply.Body)
	if answer == "" {
		return failure(InvalidArgs, "Reply with y, n, or a when offered.")
	}
	matches := func(p *pendingApproval) bool {
		return p != nil && p.answer == "" &&
			p.request.RoomID == reply.RoomID && p.request.ThreadID == reply.ThreadID &&
			p.request.SessionID == reply.SessionID
	}
	var selected *pendingApproval
	switch {
	case reply.ReplyToEventID != "":
		selected = m.pending[m.events[reply.ReplyToEventID]]
	case shortID != "":
		selected = m.pending[shortID]
	default:
		return &ErrorEnvelope{Category: ApprovalDenied, Message: "Approval requires a card or request ID.", Hint: "Reply directly to the specific approval card or include its #ID."}
	}
	if !matches(selected) || selected.eventID == "" {
		return failure(NotFound, "No matching approval request is pending.")
	}
	if designated := selected.request.ApproverID; designated != "" && designated != reply.SenderID {
		return failure(ApprovalDenied, "Only the designated approver may answer this request.")
	}
	if shortID != "" && selected.request.RequestID != shortID {
		return failure(ApprovalDenied, "The approval ID does not match the replied-to card.")
	}
	if answer == "a" && !selected.request.AllowAlways {
		return failure(ApprovalDenied, "This request allows only a one-time approval.")
	}
	selected.answer = answer
	selected.resolver = reply.SenderID
	close(selected.done)
	return nil
}

func approvalAnswer(body string) (answer, shortID string) {
	for _, part := range strings.Fields(strings.ToUpper(body)) {
		switch part {
		case "Y", "N", "A":
			if answer != "" {
				return "", ""
			}
			answer = strings.ToLower(part)
		default:
			digits, ok := strings.CutPrefix(part, "#")
			if _, err := strconv.ParseUint(digits, 16, 64); !ok || err != nil || shortID != "" {
				return "", ""
			}
			shortID = part
		}
	}
	return answer, shortID
}

func (m *ApprovalManager) Await(ctx context.Context, req ApprovalRequest) error {
	return m.await(ctx, req, nil)
}

func (m *ApprovalManager) await(ctx context.Context, req ApprovalRequest, resolver *string) error {
	m.mu.Lock()
	p := m.pending[req.RequestID]
	if p == nil || p.request != req {
		m.mu.Unlock()
		return failure(ApprovalDenied, "Approval request was revoked or its binding changed.")
	}
	m.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-p.done:
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		m.revoke(req.RequestID)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return failure(ApprovalTimeout, "Approval request timed out.")
		}
		return failure(ApprovalDenied, "Approval request was canceled.")
	}
	if m.pending[req.RequestID] != p || (p.resolver != "" && !m.users[p.resolver]) {
		return failure(ApprovalDenied, "Approval request was revoked or already consumed.")
	}
	m.revoke(req.RequestID)
	if resolver != nil {
		*resolver = p.resolver
	}
	switch p.answer {
	case "a":
		req.ApproverID = p.resolver
		m.grants[req.grantKey()] = struct{}{}
		return nil
	case "y":
		return nil
	default:
		return failure(ApprovalDenied, "The approver denied the request.")
	}
}

func (m *ApprovalManager) HasGrant(req ApprovalRequest) bool {
	_, ok := m.matchingGrant(req)
	return ok
}

func (m *ApprovalManager) matchingGrant(req ApprovalRequest) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !req.AllowAlways || req.ActionKey == "" || req.CanonicalScope == "" {
		return "", false
	}
	if req.ApproverID != "" {
		if m.users[req.ApproverID] {
			if _, ok := m.grants[req.grantKey()]; ok {
				return req.ApproverID, true
			}
		}
		return "", false
	}
	for user := range m.users {
		req.ApproverID = user
		if _, ok := m.grants[req.grantKey()]; ok {
			return user, true
		}
	}
	return "", false
}

func (m *ApprovalManager) RevokeByID(requestID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revoke(requestID)
}

func (m *ApprovalManager) RevokeForSession(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, p := range m.pending {
		if p.request.SessionID == sessionID {
			m.revoke(id)
		}
	}
	maps.DeleteFunc(m.grants, func(key grantKey, _ struct{}) bool { return key.session == sessionID })
}

func (m *ApprovalManager) RevokeForPolicyVersion(version string) int {
	count := 0
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, p := range m.pending {
		if p.request.PolicyVersion == version {
			count++
			m.revoke(id)
		}
	}
	maps.DeleteFunc(m.grants, func(key grantKey, _ struct{}) bool { return key.version == version })
	return count
}

func (m *ApprovalManager) revoke(id string) {
	if p := m.pending[id]; p != nil {
		delete(m.pending, id)
		delete(m.events, p.eventID)
		if p.answer == "" {
			close(p.done)
		}
	}
}

// IsApprover checks the current allowlist.
func (m *ApprovalManager) IsApprover(user string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.users[user]
}

// PendingCardThread resolves the thread omitted from Matrix annotations.
func (m *ApprovalManager) PendingCardThread(room, eventID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pending[m.events[eventID]]
	if p == nil || p.answer != "" || p.request.RoomID != room {
		return "", false
	}
	return p.request.ThreadID, true
}

func (m *ApprovalManager) HasPending(room, thread, session string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.pending {
		if p.answer == "" && p.request.RoomID == room && p.request.ThreadID == thread && p.request.SessionID == session {
			return true
		}
	}
	return false
}

func (m *ApprovalManager) PendingCount() int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.pending) }
