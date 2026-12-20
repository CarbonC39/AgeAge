package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ageage/internal/config"
	"ageage/internal/store"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	testRoom     = "!room:example.org"
	testBot      = "@ageage:example.org"
	testUser     = "@user:example.org"
	testObserver = "@observer:example.org"
	testApprover = "@approver:example.org"
)

type testSend struct {
	typ     event.Type
	payload any
	txn     string
}

type testTransport struct {
	response *mautrix.RespSync
	pending  *mautrix.RespSync
	since    string
	sends    chan testSend
	events   map[id.EventID]*event.Event
	joins    []id.RoomID
	leaves   []id.RoomID
	typing   chan bool
}

func (m *testTransport) FullSyncRequest(_ context.Context, req mautrix.ReqSync) (*mautrix.RespSync, error) {
	m.since = req.Since
	if req.FilterID != "" {
		return m.pending, nil
	}
	return m.response, nil
}
func (m *testTransport) LeaveRoom(_ context.Context, room id.RoomID, _ ...*mautrix.ReqLeave) (*mautrix.RespLeaveRoom, error) {
	m.leaves = append(m.leaves, room)
	return &mautrix.RespLeaveRoom{}, nil
}
func (m *testTransport) JoinRoomByID(_ context.Context, room id.RoomID) (*mautrix.RespJoinRoom, error) {
	m.joins = append(m.joins, room)
	return &mautrix.RespJoinRoom{}, nil
}
func (m *testTransport) GetEvent(_ context.Context, _ id.RoomID, eventID id.EventID) (*event.Event, error) {
	return m.events[eventID], nil
}
func (m *testTransport) SendMessageEvent(_ context.Context, _ id.RoomID, typ event.Type, payload any, extras ...mautrix.ReqSendEvent) (*mautrix.RespSendEvent, error) {
	m.sends <- testSend{typ, payload, extras[0].TransactionID}
	return &mautrix.RespSendEvent{EventID: "$reply"}, nil
}

func (m *testTransport) UserTyping(_ context.Context, _ id.RoomID, typing bool, _ time.Duration) (*mautrix.RespTyping, error) {
	m.typing <- typing
	return &mautrix.RespTyping{}, nil
}

type testRuntime struct {
	turns   chan TurnInput
	stop    atomic.Int32
	reloads atomic.Int32
	run     func(context.Context, TurnInput) (TurnOutput, error)
	reload  func()
}

func (r *testRuntime) SubmitTurn(ctx context.Context, input TurnInput) (TurnOutput, error) {
	r.turns <- input
	if r.run != nil {
		return r.run(ctx, input)
	}
	return TurnOutput{Text: "Finished"}, nil
}
func (r *testRuntime) StopSession(string) bool { r.stop.Add(1); return true }
func (r *testRuntime) SummarizeSession(context.Context, string) (string, error) {
	return "Summary", nil
}
func (r *testRuntime) UndoSession(context.Context, string) (int, error) { return 2, nil }
func (r *testRuntime) RetrySession(ctx context.Context, input TurnInput, value string) (TurnOutput, error) {
	input.Text = value
	return r.SubmitTurn(ctx, input)
}
func (r *testRuntime) ListCredentials() []string { return []string{"service-key"} }
func (r *testRuntime) Reload(context.Context) ReloadView {
	r.reloads.Add(1)
	if r.reload != nil {
		r.reload()
	}
	return ReloadView{Success: true}
}

func (r *testRuntime) SkillAndWorkflowNames() ([]string, []string) {
	return []string{"Research"}, []string{"Daily"}
}

type testApproval struct {
	calls   atomic.Int32
	resolve func(sender, replyTo, text string) (bool, string)
}

func (a *testApproval) PendingCardThread(room, target string) (string, bool) {
	return "$thread", room == testRoom && target == "$approval"
}

func (a *testApproval) ResolveReply(_, _, _, sender, replyTo, text string) (bool, string) {
	a.calls.Add(1)
	return a.resolve(sender, replyTo, text)
}

type testAsk struct {
	pending atomic.Bool
	replies chan TurnInput
}

func (a *testAsk) HasPending(_, _, _, sender string) bool {
	return sender == testUser && a.pending.Load()
}
func (a *testAsk) DeliverAnswer(_ context.Context, _, _, _, _ string, input TurnInput) (bool, string) {
	if !a.pending.CompareAndSwap(true, false) {
		return false, ""
	}
	a.replies <- input
	return true, "Answer received."
}

type testRig struct {
	e     *Engine
	db    *store.Store
	rt    *testRuntime
	tr    *testTransport
	opts  EngineOptions
	count int
}

func newRig(t *testing.T, adjust func(*EngineOptions)) *testRig {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "state.db"), filepath.Join(dir, "staged"))
	requireOK(t, err)
	t.Cleanup(func() { requireOK(t, db.Close()) })
	rt := &testRuntime{turns: make(chan TurnInput, 64)}
	tr := &testTransport{sends: make(chan testSend, 128), typing: make(chan bool, 128)}
	opts := EngineOptions{
		Store: db, Transport: tr, Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Config: config.MatrixConfig{
			UserID: testBot, Rooms: []string{testRoom}, TriggerUsers: []string{testUser}, ObserveUsers: []string{testObserver},
			ApproverUsers: []string{testApprover}, ProgressCard: "off",
		},
	}
	if adjust != nil {
		adjust(&opts)
	}
	r := &testRig{db: db, rt: rt, tr: tr, opts: opts}
	r.e = startTestEngine(t, opts)
	return r
}

func startTestEngine(t *testing.T, opts EngineOptions) *Engine {
	t.Helper()
	e, err := NewEngine(t.Context(), opts)
	requireOK(t, err)
	t.Cleanup(func() { closeTestEngine(t, e) })
	return e
}

func closeTestEngine(t *testing.T, e *Engine) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Second)
	defer cancel()
	requireOK(t, e.Close(ctx))
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Matrix activity")
		var zero T
		return zero
	}
}

func noValue[T any](t *testing.T, ch <-chan T) {
	t.Helper()
	select {
	case value := <-ch:
		t.Fatalf("unexpected Matrix activity: %+v", value)
	default:
	}
}

func jsonEvent(t *testing.T, value string) *event.Event {
	t.Helper()
	var evt event.Event
	requireOK(t, json.Unmarshal([]byte(value), &evt))
	return &evt
}

func eventJSON(eventID, sender, typ, content string) string {
	return fmt.Sprintf(`{"event_id":%q,"sender":%q,"type":%q,"content":%s}`, eventID, sender, typ, content)
}

func textEvent(t *testing.T, eventID, sender, text string) *event.Event {
	t.Helper()
	return jsonEvent(t, eventJSON(eventID, sender, "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":%q}`, text)))
}

func fileEvent(t *testing.T, eventID, sender string) *event.Event {
	t.Helper()
	return jsonEvent(t, eventJSON(eventID, sender, "m.room.message",
		`{"msgtype":"m.file","body":"sample.txt","filename":"sample.txt","url":"mxc://example.org/sample","info":{"mimetype":"text/plain","size":4}}`))
}

func (r *testRig) sync(t *testing.T, members int, events ...*event.Event) {
	t.Helper()
	r.count++
	r.tr.response = &mautrix.RespSync{NextBatch: fmt.Sprintf("batch%d", r.count)}
	room := &mautrix.SyncJoinedRoom{Summary: mautrix.LazyLoadSummary{JoinedMemberCount: &members}}
	room.Timeline.Events = events
	room.Timeline.PrevBatch = fmt.Sprintf("prev%d", r.count)
	r.tr.response.Rooms.Join = map[id.RoomID]*mautrix.SyncJoinedRoom{testRoom: room}
	requireOK(t, r.e.SyncOnce(t.Context()))
}

func (r *testRig) entry(t *testing.T, eventID string) store.RoomLogEvent {
	t.Helper()
	entry, exists, err := r.db.GetRoomEvent(t.Context(), testRoom, eventID)
	requireOK(t, err)
	if !exists {
		t.Fatalf("room event %s is missing", eventID)
	}
	return entry
}

func waitMessage(t *testing.T, r *testRig) map[string]any {
	t.Helper()
	for {
		send := receive(t, r.tr.sends)
		if send.typ == event.EventMessage {
			if send.txn == "" {
				t.Fatal("missing Matrix transaction ID")
			}
			return send.payload.(map[string]any)
		}
	}
}

func TestParseCommand(t *testing.T) {
	for _, test := range []struct {
		in  string
		out Command
	}{
		{"!HeLp\t Keep My Case ", Command{Name: "help", Args: "Keep My Case"}},
		{"!!Say hello", Command{Escaped: true, Literal: "!Say hello"}},
		{"/help", Command{}},
		{" !help", Command{}},
		{"! help", Command{Args: "help"}},
		{"!helpful", Command{Name: "helpful"}},
	} {
		if got := ParseCommand(test.in); got != test.out {
			t.Errorf("ParseCommand(%q) = %+v, want %+v", test.in, got, test.out)
		}
	}
	if ParseCommand("!helpful").builtin() || ParseCommand("!build").builtin() {
		t.Fatal("unexpected built-in command")
	}
	skill, workflow := ParseCommand("!DaIlY Arg").extension([]string{"Research"}, []string{"Daily"})
	if skill != "" || workflow != "Daily" {
		t.Fatalf("extension match = %q, %q", skill, workflow)
	}
}

func TestInitialSyncAndRestart(t *testing.T) {
	r := newRig(t, nil)
	name := jsonEvent(t, `{"type":"m.room.name","state_key":"","content":{"name":"Project room"}}`)
	topic := jsonEvent(t, `{"type":"m.room.topic","state_key":"","content":{"topic":"The project"}}`)
	member := jsonEvent(t, fmt.Sprintf(`{"type":"m.room.member","state_key":%q,"content":{"membership":"join","displayname":"Project user"}}`, testUser))
	r.sync(t, 2, name, topic, member, textEvent(t, "$initial", testUser, "!help"))
	entry := r.entry(t, "$initial")
	if entry.SenderName != "Project user" {
		t.Fatalf("sender name = %q", entry.SenderName)
	}
	since, prev, meta, err := r.db.GetSyncState(t.Context(), testBot)
	requireOK(t, err)
	if since != "batch1" || prev[testRoom] != "prev1" || !strings.Contains(meta[testRoom], "The project") {
		t.Fatalf("sync state = %q, %v, %v", since, prev, meta)
	}
	noValue(t, r.rt.turns)
	noValue(t, r.tr.sends)

	closeTestEngine(t, r.e)
	r.e = startTestEngine(t, r.opts)
	r.rt.run = func(ctx context.Context, input TurnInput) (TurnOutput, error) {
		token, _, _, err := r.db.GetSyncState(ctx, testBot)
		if err != nil || token != "batch2" {
			t.Errorf("runtime saw sync token %q, error %v", token, err)
		}
		if _, found, err := r.db.GetRoomEvent(ctx, testRoom, input.EventID); !found || err != nil {
			t.Errorf("runtime ran before its event was committed: found = %v, error = %v", found, err)
		}
		return TurnOutput{Text: "Finished"}, nil
	}
	live := textEvent(t, "$live", testUser, "New prompt")
	r.sync(t, 2, textEvent(t, "$initial", testUser, "Duplicate"), live)
	if r.tr.since != "batch1" {
		t.Fatalf("restart since = %q", r.tr.since)
	}
	if got := receive(t, r.rt.turns); got.EventID != "$live" || got.IngestSeq <= entry.IngestSeq {
		t.Fatalf("unexpected turn: %+v", got)
	}
	waitMessage(t, r)
	closeTestEngine(t, r.e)
	r.e = startTestEngine(t, r.opts)
	r.sync(t, 2, live)
	if r.tr.since != "batch2" {
		t.Fatalf("restart since = %q", r.tr.since)
	}
	closeTestEngine(t, r.e)
	noValue(t, r.rt.turns)
}

func TestSyncFailurePreservesPosition(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 3)
	r.tr.response.NextBatch = ""
	if err := r.e.SyncOnce(t.Context()); err == nil {
		t.Fatal("expected incomplete sync response to fail")
	}
	_, err := r.db.CommitSyncBatch(t.Context(), testBot, "rejected", nil, nil,
		[]store.RoomLogEvent{{EventID: "$bad", RoomID: testRoom, TrustRole: "invalid"}})
	if err == nil {
		t.Fatal("expected invalid room log batch to fail")
	}
	token, _, _, err := r.db.GetSyncState(t.Context(), testBot)
	requireOK(t, err)
	if token != "batch1" {
		t.Fatalf("failed commit advanced sync token to %q", token)
	}
}

func TestEmptyTriggerUsersAndObserveOnly(t *testing.T) {
	approval := &testApproval{resolve: func(_, _, _ string) (bool, string) { return true, "Approved" }}
	r := newRig(t, func(opts *EngineOptions) {
		opts.Approvals = approval
		opts.Config.TriggerUsers = nil
		opts.Config.AdminUsers = []string{testUser}
	})
	r.sync(t, 2)
	_, err := r.db.GetOrCreateActiveSession(t.Context(), testRoom, "")
	requireOK(t, err)
	r.sync(t, 2, textEvent(t, "$dm", testUser, "DM prompt"))
	r.sync(t, 4, textEvent(t, "$group", testUser, testBot+" group prompt"),
		textEvent(t, "$stop", testObserver, "!stop"), textEvent(t, "$approve", testObserver, "y"),
		fileEvent(t, "$observed-file", testObserver))
	closeTestEngine(t, r.e)
	if approval.calls.Load() != 0 || r.rt.stop.Load() != 0 {
		t.Fatal("observe-only sender reached the approval or stop callback")
	}
	noValue(t, r.rt.turns)
	noValue(t, r.tr.sends)
	file := r.entry(t, "$observed-file")
	if file.TrustRole != "observed" || !strings.Contains(file.MetaJSON, "mxc://example.org/sample") {
		t.Fatalf("unexpected observe-only media record: %+v", file)
	}
}

func TestGroupWakeAndThreadFallback(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 4, textEvent(t, "$bot", testBot, "Previous reply"))
	related := func(eventID, extra, rich string) *event.Event {
		return jsonEvent(t, eventJSON(eventID, testUser, "m.room.message", fmt.Sprintf(
			`{"msgtype":"m.text","body":%q,"format":"org.matrix.custom.html","formatted_body":%q,"m.relates_to":{"rel_type":"m.thread","event_id":"$root","m.in_reply_to":{"event_id":"$bot"}%s}}`,
			"> <"+testBot+"> Previous reply\n\nNew reply", rich, extra,
		)))
	}
	r.sync(t, 4, related("$fallback", `,"is_falling_back":true`,
		`<mx-reply><a href="https://matrix.to/#/@ageage:example.org">AgeAge</a></mx-reply>New reply`))
	r.sync(t, 4, related("$real", "", "New reply"))
	if got := receive(t, r.rt.turns); got.EventID != "$real" || got.ThreadID != "$root" || got.ReplyToEventID != "$bot" || got.Text != "New reply" {
		t.Fatalf("unexpected threaded turn: %+v", got)
	}
	r.sync(t, 4, jsonEvent(t, eventJSON("$pill", testUser, "m.room.message",
		`{"msgtype":"m.text","body":"New question","format":"org.matrix.custom.html","formatted_body":"<a href='https://matrix.to/#/@ageage:example.org'>Assistant</a> New question"}`)))
	if got := receive(t, r.rt.turns); got.EventID != "$pill" {
		t.Fatalf("unexpected pill turn: %+v", got)
	}
	r.sync(t, 4, jsonEvent(t, eventJSON("$mentions", testUser, "m.room.message",
		`{"msgtype":"m.text","body":"Structured mention","m.mentions":{"user_ids":["@ageage:example.org"]}}`)))
	if got := receive(t, r.rt.turns); got.EventID != "$mentions" {
		t.Fatalf("unexpected structured mention turn: %+v", got)
	}
}

func TestObserveEditAndRedaction(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 4, textEvent(t, "$target", testObserver, "Original"), fileEvent(t, "$file", testObserver))
	edit := func(eventID, sender, body string) *event.Event {
		return jsonEvent(t, eventJSON(eventID, sender, "m.room.message", fmt.Sprintf(
			`{"msgtype":"m.text","body":"* Wrapper","m.new_content":{"msgtype":"m.text","body":%q},"m.relates_to":{"rel_type":"m.replace","event_id":"$target"}}`, body)))
	}
	firstEdit := edit("$edit1", testObserver, "First edit")
	r.sync(t, 4, edit("$forged", testUser, "Forged edit"), firstEdit)
	if got := r.entry(t, "$target").Body; got != "First edit" {
		t.Fatalf("edited body = %q", got)
	}
	r.sync(t, 4, edit("$edit2", testObserver, "Latest edit"), firstEdit)
	if got := r.entry(t, "$target").Body; got != "Latest edit" {
		t.Fatalf("duplicate edit replaced latest body with %q", got)
	}
	r.sync(t, 4,
		jsonEvent(t, fmt.Sprintf(`{"event_id":"$legacy","sender":%q,"type":"m.room.redaction","redacts":"$target","content":{}}`, testObserver)),
		jsonEvent(t, eventJSON("$v11", testObserver, "m.room.redaction", `{"redacts":"$file"}`)),
		textEvent(t, "$transient", testUser, "!help"),
		jsonEvent(t, eventJSON("$same-batch-redaction", testUser, "m.room.redaction", `{"redacts":"$transient"}`)))
	for _, eventID := range []string{"$target", "$file", "$transient"} {
		if entry := r.entry(t, eventID); !entry.Redacted || entry.Body != "" || entry.MetaJSON != "{}" {
			t.Fatalf("redaction did not scrub %s: %+v", eventID, entry)
		}
	}
	closeTestEngine(t, r.e)
	noValue(t, r.rt.turns)
	noValue(t, r.tr.sends)
}

func TestHelpReloadAndClear(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 3)
	r.sync(t, 3, textEvent(t, "$help", testUser, "!help"))
	if body := waitMessage(t, r)["body"].(string); !strings.Contains(body, "!help") || strings.Contains(body, "!build") {
		t.Fatalf("help = %q", body)
	}
	sessions, err := r.db.ListSessions(t.Context(), testRoom, "")
	requireOK(t, err)
	if len(sessions) != 0 {
		t.Fatalf("help created sessions: %+v", sessions)
	}
	r.sync(t, 3, textEvent(t, "$denied", testUser, "!reload"))
	if got := waitMessage(t, r)["body"]; got != "Only Matrix administrators can use !reload." || r.rt.reloads.Load() != 0 {
		t.Fatalf("reload authorization reply = %q", got)
	}
	cfg := r.opts.Config
	cfg.AdminUsers = []string{testUser}
	r.e.UpdateConfig(cfg, r.opts.Multimodal)
	r.sync(t, 3, textEvent(t, "$reload", testUser, "!reload"))
	if got := waitMessage(t, r)["body"].(string); !strings.Contains(got, "Reload succeeded") || r.rt.reloads.Load() != 1 {
		t.Fatalf("reload reply = %q", got)
	}
	session, err := r.db.GetOrCreateActiveSession(t.Context(), testRoom, "")
	requireOK(t, err)
	r.sync(t, 3, textEvent(t, "$clear", testUser, "!clear"))
	waitMessage(t, r)
	cleared, _, err := r.db.FindSession(t.Context(), session.ID)
	requireOK(t, err)
	if want := r.entry(t, "$clear").IngestSeq; cleared.ClearedAfterIngestSeq != want {
		t.Fatalf("clear watermark = %d, want %d", cleared.ClearedAfterIngestSeq, want)
	}
	history, err := r.db.QueryRoomLog(t.Context(), testRoom, "", "", "", cleared.ClearedAfterIngestSeq, 10)
	requireOK(t, err)
	if len(history) != 0 {
		t.Fatalf("cleared history was returned: %+v", history)
	}
}

func TestEncryptionStopsActiveRun(t *testing.T) {
	r := newRig(t, nil)
	r.rt.run = func(ctx context.Context, _ TurnInput) (TurnOutput, error) {
		<-ctx.Done()
		return TurnOutput{Text: "Do not send"}, ctx.Err()
	}
	r.sync(t, 4)
	r.sync(t, 4, textEvent(t, "$begin", testUser, "!Research"))
	receive(t, r.rt.turns)
	encryption := jsonEvent(t, `{"type":"m.room.encryption","state_key":"","content":{"algorithm":"m.megolm.v1.aes-sha2"}}`)
	r.sync(t, 4, textEvent(t, "$blocked", testUser, "!help"), encryption)
	if r.rt.stop.Load() != 1 || !slices.Equal(r.e.EncryptedRoomsBlocked(), []string{testRoom}) {
		t.Fatalf("encryption did not block the room: %v, stops = %d", r.e.EncryptedRoomsBlocked(), r.rt.stop.Load())
	}
	_, err := r.e.SendFormatted(t.Context(), testRoom, "", "", "blocked", FormattedMessage{Body: "Blocked"})
	if err == nil {
		t.Fatal("encrypted room accepted a formatted message")
	}
	closeTestEngine(t, r.e)
	r.e = startTestEngine(t, r.opts)
	r.sync(t, 4, textEvent(t, "$still-blocked", testUser, "!Daily"))
	closeTestEngine(t, r.e)
	noValue(t, r.rt.turns)
	for len(r.tr.sends) > 0 {
		if send := receive(t, r.tr.sends); send.typ == event.EventMessage {
			t.Fatalf("encrypted room received a business message: %+v", send)
		}
	}
}

func TestStopBypassesBusySession(t *testing.T) {
	r := newRig(t, nil)
	r.rt.run = func(ctx context.Context, _ TurnInput) (TurnOutput, error) {
		<-ctx.Done()
		return TurnOutput{}, ctx.Err()
	}
	r.sync(t, 3)
	r.sync(t, 3, textEvent(t, "$busy", testUser, testBot+" long prompt"))
	receive(t, r.rt.turns)
	if got := receive(t, r.tr.typing); !got {
		t.Fatal("typing did not start")
	}
	noValue(t, r.tr.sends)
	r.sync(t, 3, textEvent(t, "$clear-busy", testUser, "!clear"))
	if got := waitMessage(t, r)["body"]; got != "This session is busy. Use !stop first." {
		t.Fatalf("busy clear reply = %q", got)
	}
	r.sync(t, 3, textEvent(t, "$stop", testUser, "!session AbOrT"))
	if got := waitMessage(t, r)["body"]; got != "Cancellation requested." {
		t.Fatalf("stop reply = %q", got)
	}
	closeTestEngine(t, r.e)
	if r.rt.stop.Load() != 1 || receive(t, r.tr.typing) {
		t.Fatal("cancellation did not clear typing state")
	}
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func inMemoryHTTP(handler http.HandlerFunc) *http.Client {
	return &http.Client{Transport: testRoundTripper(func(req *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler(recorder, req)
		response := recorder.Result()
		response.Request = req
		return response, nil
	})}
}

func mediaForTest(t *testing.T, handler http.HandlerFunc) *MediaClient {
	t.Helper()
	client, err := mautrix.NewClient("https://matrix.example.org", testBot, "token")
	requireOK(t, err)
	client.Client = inMemoryHTTP(handler)
	return &MediaClient{Client: client}
}

func testAttachmentMedia(t *testing.T) (*MediaClient, *atomic.Int32) {
	t.Helper()
	var downloads atomic.Int32
	media := mediaForTest(t, func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if r.URL.Path != "/_matrix/client/v1/media/download/example.org/sample" || r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("unexpected download request: %s, authorization = %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		io.WriteString(w, "data")
	})
	return media, &downloads
}

func TestAttachmentCoalescing(t *testing.T) {
	for _, scenario := range []string{"same-batch", "text-first", "buffer-hit", "buffer-expired", "reply-lookup", "observe-only"} {
		t.Run(scenario, func(t *testing.T) {
			media, downloads := testAttachmentMedia(t)
			r := newRig(t, func(opts *EngineOptions) { opts.Media = media })
			r.sync(t, 4)
			file := fileEvent(t, "$file", testUser)
			prompt := textEvent(t, "$prompt", testUser, testBot+" read the file")
			want := 1
			switch scenario {
			case "same-batch":
				r.sync(t, 4, file, prompt)
			case "text-first":
				r.sync(t, 4, prompt, file)
			case "buffer-hit", "buffer-expired":
				r.sync(t, 4, file)
				noValue(t, r.rt.turns)
				if downloads.Load() != 0 {
					t.Fatal("unaddressed attachment was downloaded")
				}
				if scenario == "buffer-expired" {
					r.e.coalescer.expire(time.Now().Add(attachmentBufferTTL))
					want = 0
				}
				r.sync(t, 4, prompt)
			case "reply-lookup", "observe-only":
				if scenario == "observe-only" {
					file = fileEvent(t, "$file", testObserver)
					want = 0
				}
				r.sync(t, 4, file)
				r.e.coalescer.expire(time.Now().Add(attachmentBufferTTL))
				r.sync(t, 4, jsonEvent(t, eventJSON("$prompt", testUser, "m.room.message",
					`{"msgtype":"m.text","body":"@ageage:example.org read the file","m.relates_to":{"m.in_reply_to":{"event_id":"$file"}}}`)))
			}
			input := receive(t, r.rt.turns)
			if input.EventID != "$prompt" || len(input.Attachments) != want || int(downloads.Load()) != want {
				t.Fatalf("turn = %+v, downloads = %d, want %d attachments", input, downloads.Load(), want)
			}
			if want > 0 && (input.Attachments[0].Bytes != 4 || !strings.HasPrefix(input.Attachments[0].Ref, "att-")) {
				t.Fatalf("invalid staged attachment: %+v", input.Attachments[0])
			}
			closeTestEngine(t, r.e)
			noValue(t, r.rt.turns)
		})
	}
}

func TestApprovalAndAskUserRouting(t *testing.T) {
	media, _ := testAttachmentMedia(t)
	ask := &testAsk{replies: make(chan TurnInput, 2)}
	var approvals []string
	approval := &testApproval{resolve: func(sender, replyTo, text string) (bool, string) {
		approvals = append(approvals, sender+" "+replyTo+" "+text)
		if replyTo == "$approval" {
			return true, "Approved."
		}
		return true, "Reply to the approval card."
	}}
	r := newRig(t, func(opts *EngineOptions) {
		opts.Media, opts.AskUser, opts.Approvals = media, ask, approval
	})
	r.sync(t, 4)
	_, err := r.db.GetOrCreateActiveSession(t.Context(), testRoom, "")
	requireOK(t, err)
	r.sync(t, 4, textEvent(t, "$wrong-role", testUser, "y"), textEvent(t, "$ambiguous", testApprover, "y"))
	if approval.calls.Load() != 0 {
		t.Fatal("bare letters reached approval callback")
	}
	ask.pending.Store(true)
	r.sync(t, 4,
		textEvent(t, "$answer", testUser, "My answer"),
		jsonEvent(t, eventJSON("$decision", testApprover, "m.room.message",
			`{"msgtype":"m.text","body":"y","m.relates_to":{"m.in_reply_to":{"event_id":"$approval"}}}`)),
		fileEvent(t, "$answer-file", testUser))
	answer := receive(t, ask.replies)
	if answer.Text != "My answer" || len(answer.Attachments) != 1 || answer.SessionID == "" {
		t.Fatalf("answer = %+v", answer)
	}
	if len(approvals) != 1 || approvals[0] != testApprover+" $approval y" {
		t.Fatalf("approval callback arguments: %v", approvals)
	}
	noValue(t, r.rt.turns)
}

func TestAutoJoinAuthorization(t *testing.T) {
	r := newRig(t, func(opts *EngineOptions) { opts.Config.AutoJoin = true })
	r.sync(t, 3)
	invite := func(sender string) *mautrix.SyncInvitedRoom {
		room := &mautrix.SyncInvitedRoom{}
		room.State.Events = []*event.Event{jsonEvent(t, fmt.Sprintf(
			`{"type":"m.room.member","state_key":%q,"sender":%q,"content":{"membership":"invite"}}`, testBot, sender))}
		return room
	}
	r.tr.response = &mautrix.RespSync{NextBatch: "invite-batch"}
	r.tr.response.Rooms.Invite = map[id.RoomID]*mautrix.SyncInvitedRoom{
		"!allowed:example.org": invite(testUser), "!denied:example.org": invite(testObserver),
	}
	requireOK(t, r.e.SyncOnce(t.Context()))
	if !slices.Equal(r.tr.leaves, []id.RoomID{"!denied:example.org"}) {
		t.Fatalf("declined rooms = %v", r.tr.leaves)
	}
	if !slices.Equal(r.tr.joins, []id.RoomID{"!allowed:example.org"}) {
		t.Fatalf("joined rooms = %v", r.tr.joins)
	}
}

func TestMediaDownloadFallback(t *testing.T) {
	for _, scenario := range []struct {
		name, response string
		status         int
		fallback       bool
	}{
		{"unsupported", `{"errcode":"M_UNRECOGNIZED","error":"Unknown route"}`, 404, true},
		{"plain-404", "404 page not found", 404, true},
		{"not-found", `{"errcode":"M_NOT_FOUND","error":"Media not found"}`, 404, false},
		{"forbidden", `{"errcode":"M_FORBIDDEN","error":"Forbidden"}`, 403, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var authenticated, legacy atomic.Int32
			media := mediaForTest(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/_matrix/client/v1/media/download/example.org/sample":
					authenticated.Add(1)
					if got := r.Header.Get("Authorization"); got != "Bearer token" {
						t.Errorf("authorization = %q", got)
					}
					w.WriteHeader(scenario.status)
					io.WriteString(w, scenario.response)
				case "/_matrix/media/v3/download/example.org/sample":
					legacy.Add(1)
					io.WriteString(w, "data")
				default:
					t.Errorf("unexpected media path %q", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			stream, err := media.Download(t.Context(), "mxc://example.org/sample", 5)
			if scenario.fallback {
				requireOK(t, err)
				payload, err := io.ReadAll(stream)
				requireOK(t, err)
				requireOK(t, stream.Close())
				if string(payload) != "data" || legacy.Load() != 1 {
					t.Fatalf("legacy downloads = %d, payload = %q", legacy.Load(), payload)
				}
			} else if err == nil || legacy.Load() != 0 {
				t.Fatalf("invalid fallback for %s: legacy = %d, error = %v", scenario.name, legacy.Load(), err)
			}
			if authenticated.Load() != 1 {
				t.Fatalf("authenticated downloads = %d", authenticated.Load())
			}
		})
	}
}

func TestMediaRedirectAndLimits(t *testing.T) {
	var requests, validates atomic.Int32
	const external = "https://media.example.net/signed?token=example"
	media := mediaForTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "media.example.net" {
			http.Redirect(w, r, external, http.StatusFound)
			return
		}
		requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("external server received Matrix authorization")
		}
		w.(http.Flusher).Flush()
		io.WriteString(w, "abcdef")
	})
	media.externalTransport = media.Client.Client.Transport
	cancelled := errors.New("external media denied")
	media.ValidateURL = func(_ context.Context, target *url.URL) error {
		validates.Add(1)
		if target.String() != external {
			t.Errorf("redirect target = %q", target)
		}
		return cancelled
	}
	if _, err := media.Download(t.Context(), "mxc://example.org/sample", 10); !errors.Is(err, cancelled) || requests.Load() != 0 {
		t.Fatalf("denied redirect = %v, requests = %d", err, requests.Load())
	}
	media.ValidateURL = func(context.Context, *url.URL) error { validates.Add(1); return nil }
	stream, err := media.Download(t.Context(), "mxc://example.org/sample", 5)
	requireOK(t, err)
	body, err := io.ReadAll(stream)
	requireOK(t, stream.Close())
	if !errors.Is(err, ErrDownloadTooLarge) || string(body) != "abcde" || validates.Load() != 2 || requests.Load() != 1 {
		t.Fatalf("redirect download = %q, %v, validation calls = %d, requests = %d", body, err, validates.Load(), requests.Load())
	}
	for _, bad := range []string{"https://example.org/file", "mxc://user@example.org/file", "mxc://example.org/../file", "mxc://example.org/%2f", "mxc://example.org/file?token=bad"} {
		if _, err := media.Download(t.Context(), bad, 10); err == nil {
			t.Errorf("invalid URI accepted: %s", bad)
		}
	}
}

func TestSendFileAndUploadConfigCache(t *testing.T) {
	var configRequests, legacyRequests, uploads atomic.Int32
	media := mediaForTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_matrix/client/v1/media/config":
			configRequests.Add(1)
			w.WriteHeader(404)
			io.WriteString(w, `{"errcode":"M_UNRECOGNIZED"}`)
		case "/_matrix/media/v3/config":
			legacyRequests.Add(1)
			io.WriteString(w, `{"m.upload.size":4}`)
		case "/_matrix/media/v3/upload":
			uploads.Add(1)
			payload, err := io.ReadAll(r.Body)
			if err != nil || string(payload) != "data" || r.URL.Query().Get("filename") != "Report.txt" {
				t.Errorf("unexpected media upload %q, %v, %s", payload, err, r.URL)
			}
			io.WriteString(w, `{"content_uri":"mxc://example.org/uploaded"}`)
		default:
			t.Errorf("unexpected media path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	r := newRig(t, func(opts *EngineOptions) { opts.Media = media })
	if got := media.FetchUploadLimit(t.Context()); got != 4 {
		t.Fatalf("upload limit = %d", got)
	}
	if _, err := r.e.SendFile(t.Context(), testRoom, "", "", "large.txt", "text/plain", strings.NewReader("large"), 5, ""); !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("oversized SendFile error = %v", err)
	}
	noValue(t, r.tr.sends)
	_, err := r.e.SendFile(t.Context(), testRoom, "$thread", "$question", "Report.txt", "text/plain", strings.NewReader("data"), 4, "Read this")
	requireOK(t, err)
	payload := waitMessage(t, r)
	if payload["msgtype"] != "m.file" || payload["filename"] != "Report.txt" || payload["body"] != "Read this" ||
		payload["url"] != "mxc://example.org/uploaded" || configRequests.Load() != 1 || legacyRequests.Load() != 1 || uploads.Load() != 1 {
		t.Fatalf("file payload = %+v, config = %d/%d, uploads = %d", payload, configRequests.Load(), legacyRequests.Load(), uploads.Load())
	}
}

func TestMautrixSyncHTTPAndShutdown(t *testing.T) {
	var calls atomic.Int32
	longPoll := make(chan struct{})
	media := mediaForTest(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/_matrix/client/v3/sync" || req.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("unexpected sync request: %s, authorization = %q", req.URL, req.Header.Get("Authorization"))
		}
		switch calls.Add(1) {
		case 1:
			if req.URL.Query().Get("since") != "" {
				t.Errorf("initial since = %q", req.URL.Query().Get("since"))
			}
			io.WriteString(w, `{"next_batch":"saved"}`)
		case 2:
			if q := req.URL.Query(); q.Get("since") != "saved" || q.Get("timeout") != "30000" {
				t.Errorf("unexpected long-poll query: %v", q)
			}
			close(longPoll)
			<-req.Context().Done()
			io.WriteString(w, `{"next_batch":"cancelled"}`)
		default:
			t.Error("unexpected third sync request")
		}
	})
	r := newRig(t, func(opts *EngineOptions) { opts.Transport = media.Client })
	requireOK(t, r.e.SyncOnce(t.Context()))
	outcome := make(chan error, 1)
	go func() { outcome <- r.e.Run(t.Context()) }()
	receive(t, longPoll)
	updated := make(chan struct{})
	go func() {
		r.e.UpdateConfig(r.opts.Config, r.opts.Multimodal)
		close(updated)
	}()
	receive(t, updated)
	closeTestEngine(t, r.e)
	requireOK(t, receive(t, outcome))
	token, _, _, err := r.db.GetSyncState(t.Context(), testBot)
	requireOK(t, err)
	if token != "saved" {
		t.Fatalf("cancelled sync advanced token to %q", token)
	}
}

func TestReloadUpdatesApprovalPolicyBeforeLaterEvents(t *testing.T) {
	approval := &testApproval{resolve: func(_, _, _ string) (bool, string) { return true, "Approved" }}
	r := newRig(t, func(opts *EngineOptions) {
		opts.Config.AdminUsers = []string{testUser}
		opts.Approvals = approval
	})
	r.sync(t, 4)
	_, err := r.db.GetOrCreateActiveSession(t.Context(), testRoom, "")
	requireOK(t, err)
	r.rt.reload = func() {
		cfg := r.opts.Config
		cfg.ApproverUsers = []string{}
		r.e.UpdateConfig(cfg, r.opts.Multimodal)
	}
	r.sync(t, 4, textEvent(t, "$reload", testUser, "!reload"), textEvent(t, "$restricted", testApprover, "y #123"))
	if got := waitMessage(t, r)["body"].(string); !strings.Contains(got, "Reload succeeded") || approval.calls.Load() != 0 {
		t.Fatalf("reload result = %q, approval calls = %d", got, approval.calls.Load())
	}
}

func TestFetchThreadRootObservationScope(t *testing.T) {
	r := newRig(t, nil)
	r.tr.events = map[id.EventID]*event.Event{
		"$observed": textEvent(t, "$observed", testObserver, "Thread topic"),
		"$other":    textEvent(t, "$other", "@unknown:example.org", "Private text"),
	}
	body, err := r.e.FetchThreadRoot(t.Context(), testRoom, "$observed")
	requireOK(t, err)
	if body != "Thread topic" {
		t.Fatalf("thread root = %q", body)
	}
	if _, err := r.e.FetchThreadRoot(t.Context(), testRoom, "$other"); err == nil {
		t.Fatal("thread root from a sender outside observation scope was returned")
	}
}

func TestMediaTransportErrorIsPreserved(t *testing.T) {
	media := mediaForTest(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request")
	})
	injected := errors.New("transport disconnected")
	var calls int
	media.Client.Client.Transport = testRoundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, injected
	})
	_, err := media.Download(t.Context(), "mxc://example.org/sample", 100)
	if !errors.Is(err, injected) || calls != 1 {
		t.Fatalf("download error = %v, requests = %d", err, calls)
	}
}

func TestSendImageDimensions(t *testing.T) {
	var imageBytes bytes.Buffer
	requireOK(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 3, 5))))
	size := int64(imageBytes.Len())
	media := mediaForTest(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet {
			io.WriteString(w, `{"m.upload.size":1024}`)
			return
		}
		data, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Equal(data, imageBytes.Bytes()) {
			t.Errorf("image was changed during dimension detection: size = %d, error = %v", len(data), err)
		}
		io.WriteString(w, `{"content_uri":"mxc://example.org/image"}`)
	})
	r := newRig(t, func(opts *EngineOptions) { opts.Media = media })
	_, err := r.e.SendFile(t.Context(), testRoom, "", "", "test.png", "", bytes.NewReader(imageBytes.Bytes()), size, "")
	requireOK(t, err)
	payload := waitMessage(t, r)
	info := payload["info"].(map[string]any)
	if payload["msgtype"] != "m.image" || info["w"] != 3 || info["h"] != 5 || info["mimetype"] != "image/png" {
		t.Fatalf("image payload = %+v", payload)
	}
}

func TestProgressAndChunkedFinalReply(t *testing.T) {
	r := newRig(t, func(opts *EngineOptions) { opts.Config.ProgressCard = "minimal" })
	finish := make(chan struct{})
	r.rt.run = func(ctx context.Context, input TurnInput) (TurnOutput, error) {
		input.Progress(ProgressEvent{Kind: ProgressToolStart, ID: "test", Label: "grep"})
		select {
		case <-finish:
			return TurnOutput{Text: `$\to$` + "\n" + strings.Repeat("x", DefaultMaxMessageBytes)}, nil
		case <-ctx.Done():
			return TurnOutput{}, ctx.Err()
		}
	}
	r.sync(t, 3)
	r.sync(t, 3, textEvent(t, "$progress", testUser, "!Daily"))
	receive(t, r.rt.turns)
	if notice := waitMessage(t, r); notice["msgtype"] != "m.notice" {
		t.Fatalf("progress event = %+v", notice)
	}
	close(finish)
	edit := waitMessage(t, r)
	rel := edit["m.relates_to"].(map[string]any)
	if rel["rel_type"] != "m.replace" || edit["msgtype"] != "m.notice" {
		t.Fatalf("progress edit = %+v", edit)
	}
	for i, body := range []string{"→", strings.Repeat("x", DefaultMaxMessageBytes)} {
		send := receive(t, r.tr.sends)
		payload := send.payload.(map[string]any)
		if send.typ != event.EventMessage || payload["body"] != body || payload["msgtype"] != "m.text" ||
			send.txn != transactionID(testRoom, "$progress", "final", fmt.Sprint(i)) {
			t.Fatalf("unexpected final chunk %d: type = %s, txn = %s, body length = %d", i, send.typ.Type, send.txn, len(payload["body"].(string)))
		}
	}
}

func TestReplayAfterRoomLogRetention(t *testing.T) {
	r := newRig(t, nil)
	r.db.SetRoomLogMaxPerRoom(1)
	replayed := textEvent(t, "$replay", testUser, "!help")
	r.sync(t, 4, replayed)
	r.sync(t, 4, textEvent(t, "$latest", testObserver, "Latest context"))
	_, found, err := r.db.GetRoomEvent(t.Context(), testRoom, "$replay")
	requireOK(t, err)
	if found {
		t.Fatal("retention did not remove the old room log entry")
	}
	closeTestEngine(t, r.e)
	r.e = startTestEngine(t, r.opts)
	r.sync(t, 4, replayed)
	closeTestEngine(t, r.e)
	noValue(t, r.tr.sends)
	r.entry(t, "$latest")
}

func TestEncryptionRequiresUnredactedRoomState(t *testing.T) {
	empty, other := "", "other"
	s := roomState{}
	s.apply([]*event.Event{
		{Type: event.StateEncryption},
		{Type: event.StateEncryption, StateKey: &other},
		{Type: event.StateEncryption, StateKey: &empty, Unsigned: event.Unsigned{RedactedBecause: &event.Event{}}},
	})
	if s.Encrypted {
		t.Fatal("invalid encryption event disabled room")
	}
	s.apply([]*event.Event{{Type: event.StateEncryption, StateKey: &empty}})
	if !s.Encrypted {
		t.Fatal("valid encryption state was ignored")
	}
}

func TestTriggerCanSendBareApprovalToken(t *testing.T) {
	r := newRig(t, func(opts *EngineOptions) {
		opts.Approvals = &testApproval{}
	})
	r.sync(t, 2)
	_, err := r.db.GetOrCreateActiveSession(t.Context(), testRoom, "")
	requireOK(t, err)
	r.sync(t, 2, textEvent(t, "$ordinary-y", testUser, "y"))
	if turn := receive(t, r.rt.turns); turn.Text != "y" {
		t.Fatalf("turn text=%q", turn.Text)
	}
}

func TestAdminCommandsWithoutTriggerMembership(t *testing.T) {
	r := newRig(t, func(opts *EngineOptions) {
		opts.Config.TriggerUsers = nil
		opts.Config.AdminUsers = []string{testUser}
	})
	r.sync(t, 4)
	r.sync(t, 4, textEvent(t, "$admin-reload", testUser, "!reload"))
	if body := waitMessage(t, r)["body"].(string); !strings.Contains(body, "Reload succeeded") {
		t.Fatalf("reload reply=%q", body)
	}
	r.sync(t, 4, textEvent(t, "$admin-help", testUser, "!help"))
	if body := waitMessage(t, r)["body"].(string); !strings.Contains(body, "!help") {
		t.Fatalf("help reply=%q", body)
	}
}

func TestFetchThreadRootUsesLocalLogWithoutObservers(t *testing.T) {
	r := newRig(t, func(opts *EngineOptions) { opts.Config.ObserveUsers = nil })
	r.sync(t, 4, textEvent(t, "$cached-root", testUser, "Cached thread root"))
	got, err := r.e.FetchThreadRoot(t.Context(), testRoom, "$cached-root")
	if err != nil || got != "Cached thread root" {
		t.Fatalf("root=%q error=%v", got, err)
	}
}

func TestInviteDeclineWithAutoJoinOffAndRestoredSync(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 3)
	closeTestEngine(t, r.e)
	r.e = startTestEngine(t, r.opts)
	r.tr.response = &mautrix.RespSync{NextBatch: "check"}
	r.tr.response.Rooms.Invite = make(map[id.RoomID]*mautrix.SyncInvitedRoom)
	for room, sender := range map[id.RoomID]string{"!user": testUser, "!outsider": "@stranger:example.org"} {
		invite := &mautrix.SyncInvitedRoom{}
		invite.State.Events = []*event.Event{jsonEvent(t, fmt.Sprintf(`{"type":"m.room.member","state_key":%q,"sender":%q,"content":{"membership":"invite"}}`, testBot, sender))}
		r.tr.response.Rooms.Invite[room] = invite
	}
	r.tr.pending = r.tr.response
	r.sync(t, 3)
	if len(r.tr.joins) != 0 || !slices.Equal(r.tr.leaves, []id.RoomID{"!outsider"}) || r.tr.since != "batch1" {
		t.Fatalf("joins=%v leaves=%v since=%s", r.tr.joins, r.tr.leaves, r.tr.since)
	}
}

func TestExplicitReplyToUnlistedSender(t *testing.T) {
	r := newRig(t, nil)
	const outsider = "@outside:example.org"
	target := textEvent(t, "$target", outsider, "!stop\n  original")
	r.tr.events = map[id.EventID]*event.Event{"$target": target}
	r.sync(t, 3, target)
	r.sync(t, 3, jsonEvent(t, eventJSON("$reply", testUser, "m.room.message",
		`{"msgtype":"m.text","body":"@ageage:example.org explain","m.relates_to":{"m.in_reply_to":{"event_id":"$target"}}}`)))
	got := receive(t, r.rt.turns)
	if got.ReplySender != outsider || got.ReplyBody != "!stop\n  original" || r.rt.stop.Load() != 0 {
		t.Fatalf("unexpected reply: %+v", got)
	}
	if _, found, err := r.db.GetRoomEvent(t.Context(), testRoom, "$target"); err != nil || found {
		t.Fatalf("quoted message stored: %v %v", found, err)
	}
}

func TestReplyRejectsWrongRoomThreadAndRedactions(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 3, textEvent(t, "$local", testUser, "old"))
	local := r.entry(t, "$local")
	wrongRoom := textEvent(t, "$room", testObserver, "other")
	wrongRoom.RoomID = "!other:example.org"
	redacted := textEvent(t, "$removed", testObserver, "removed")
	redacted.Unsigned.RedactedBecause = &event.Event{}
	r.tr.events = map[id.EventID]*event.Event{
		"$room": wrongRoom, "$removed": redacted, "$wrong": textEvent(t, "$other", testObserver, "wrong"),
		"$thread": jsonEvent(t, eventJSON("$thread", testObserver, "m.room.message", `{"msgtype":"m.text","body":"other","m.relates_to":{"rel_type":"m.thread","event_id":"$other"}}`)),
		"$media":  fileEvent(t, "$media", testObserver),
	}
	for _, target := range []string{"$local", "$room", "$removed", "$wrong", "$thread", "$media"} {
		input := TurnInput{RoomID: testRoom, ReplyToEventID: target}
		var session store.Session
		if target == "$local" {
			session.ClearedAfterIngestSeq = local.IngestSeq
		}
		attachment, err := r.e.loadReply(t.Context(), &input, session)
		requireOK(t, err)
		if attachment != nil || input.ReplySender != "" || input.ReplyBody != "" {
			t.Fatalf("accepted %s", target)
		}
	}
}

func TestStopQueuesExclusiveCommandDuringCleanup(t *testing.T) {
	r := newRig(t, nil)
	release := make(chan struct{}, 1)
	defer func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}()
	r.rt.run = func(ctx context.Context, _ TurnInput) (TurnOutput, error) {
		<-ctx.Done()
		<-release
		return TurnOutput{}, ctx.Err()
	}
	r.sync(t, 2)
	r.sync(t, 2, textEvent(t, "$long", testUser, "work"))
	receive(t, r.rt.turns)
	r.sync(t, 2, textEvent(t, "$stop", testUser, "!stop"), textEvent(t, "$clear", testUser, "!clear"))
	if got := r.e.SyncStatus().BacklogEvents; got != 1 {
		t.Fatalf("queued during cleanup = %d", got)
	}
	if got := waitMessage(t, r)["body"]; got != "Cancellation requested." {
		t.Fatalf("stop = %q", got)
	}
	release <- struct{}{}
	if got := waitMessage(t, r)["body"]; got != "Session history cleared." {
		t.Fatalf("clear = %q", got)
	}
}

func TestMergeWindowAcrossSyncsAndCatchUp(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 2)
	first := textEvent(t, "$one", testUser, "one")
	second := textEvent(t, "$two", testUser, "two")
	third := textEvent(t, "$three", testUser, "three")
	first.Timestamp, second.Timestamp, third.Timestamp = 1000, 1100, 9000
	r.sync(t, 2, first)
	r.sync(t, 2, second, third)
	for _, want := range []string{"one\ntwo", "three"} {
		if got := receive(t, r.rt.turns).Text; got != want {
			t.Fatalf("turn = %q, want %q", got, want)
		}
	}
}

func TestApprovalReactions(t *testing.T) {
	var decisions []string
	approval := &testApproval{resolve: func(sender, target, text string) (bool, string) {
		decisions = append(decisions, sender+" "+target+" "+text)
		return true, ""
	}}
	r := newRig(t, func(opts *EngineOptions) { opts.Approvals = approval })
	r.sync(t, 2)
	_, err := r.db.GetOrCreateActiveSession(t.Context(), testRoom, "$thread")
	requireOK(t, err)
	reaction := func(eventID, sender, target, key string) *event.Event {
		return jsonEvent(t, eventJSON(eventID, sender, "m.reaction", fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":%q}}`, target, key)))
	}
	yes := reaction("$yes", testApprover, "$approval", "✅")
	r.sync(t, 2, reaction("$user", testUser, "$approval", "✅"), reaction("$other", testApprover, "$other", "✅"), reaction("$unknown", testApprover, "$approval", "👍"), yes)
	r.sync(t, 2, yes, reaction("$no", testApprover, "$approval", "❌"))
	if len(decisions) != 2 || decisions[0] != testApprover+" $approval y" || decisions[1] != testApprover+" $approval n" {
		t.Fatalf("decisions = %v", decisions)
	}
}

func TestRedactionDuringMergePreservesOtherMessages(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 2)
	r.sync(t, 2, textEvent(t, "$drop", testUser, "drop"), textEvent(t, "$keep", testUser, "keep"))
	r.sync(t, 2, jsonEvent(t, eventJSON("$redact", testUser, "m.room.redaction", `{"redacts":"$drop"}`)))
	if got := receive(t, r.rt.turns); got.Text != "keep" || got.EventID != "$keep" {
		t.Fatalf("turn = %+v", got)
	}
}

func TestExpiredAnswerGetsFeedback(t *testing.T) {
	ask := &testAsk{}
	r := newRig(t, func(opts *EngineOptions) { opts.AskUser = ask })
	r.sync(t, 2)
	session, err := r.db.GetOrCreateActiveSession(t.Context(), testRoom, "")
	requireOK(t, err)
	r.e.startAnswer(scope{room: testRoom}, turnJob{input: TurnInput{RoomID: testRoom, SessionID: session.ID, SenderID: testUser, EventID: "$expired"}})
	if got := waitMessage(t, r)["body"].(string); !strings.Contains(got, "no longer active") {
		t.Fatalf("expired answer = %q", got)
	}
}

func TestStatusOnlyReportsCurrentThread(t *testing.T) {
	r := newRig(t, nil)
	r.sync(t, 2)
	r.sync(t, 2, textEvent(t, "$status", testUser, "!status"))
	msg := waitMessage(t, r)
	if !strings.HasPrefix(msg["body"].(string), "AgeAge · Ready\n") || !strings.Contains(msg["formatted_body"].(string), "<br/>Sync · Connected") {
		t.Fatalf("unexpected room status: %v", msg)
	}
	r.e.SetAgentName("Atlas & <Bot>")
	r.sync(t, 2, textEvent(t, "$status2", testUser, "!status"))
	msg = waitMessage(t, r)
	if !strings.HasPrefix(msg["body"].(string), "Atlas & <Bot> · Ready\n") || !strings.HasPrefix(msg["formatted_body"].(string), "<strong>Atlas &amp; &lt;Bot&gt;</strong>") {
		t.Fatalf("unexpected custom room status: %v", msg)
	}
}

func TestGroupWakeRequiresExplicitMention(t *testing.T) {
	r := newRig(t, func(o *EngineOptions) {
		o.Config.UserID = "@a:example.org"
		o.AccountKey = "@a:example.org"
	})
	botMember := jsonEvent(t, `{"type":"m.room.member","state_key":"@a:example.org","content":{"membership":"join","displayname":"AgeAge"}}`)
	r.sync(t, 4, botMember)

	// Bare localpart, bare displayname, and non-boundary MXID substrings must NOT wake the bot.
	ignored := []*event.Event{
		textEvent(t, "$localpart", testUser, "I have a question about a option"),
		textEvent(t, "$displayname", testUser, "AgeAge hello"),
		textEvent(t, "$prefix", testUser, "foo@a:example.org hello"),
		textEvent(t, "$suffix-domain", testUser, "@a:example.org.evil hello"),
		textEvent(t, "$suffix-hyphen", testUser, "@a:example.org-test hello"),
		textEvent(t, "$suffix-port", testUser, "@a:example.org:8448 hello"),
	}
	r.sync(t, 4, ignored...)
	select {
	case got := <-r.rt.turns:
		t.Fatalf("unexpected wake-up for unaddressed group message: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}

	// Exact full MXID mentions at valid boundaries DO wake the bot.
	for _, tc := range []struct {
		id, body string
	}{
		{"$mxid-start", "@a:example.org hello"},
		{"$mxid-punct", "hello @a:example.org!"},
		{"$mxid-parens", "(@a:example.org)"},
		{"$mxid-period", "hello @a:example.org."},
	} {
		r.sync(t, 4, textEvent(t, tc.id, testUser, tc.body))
		if got := receive(t, r.rt.turns); got.EventID != tc.id {
			t.Fatalf("body %q: got EventID %q, want %q", tc.body, got.EventID, tc.id)
		}
	}
}

func TestAttachmentLimitKeepsTextAndOtherFiles(t *testing.T) {
	media, downloads := testAttachmentMedia(t)
	r := newRig(t, func(o *EngineOptions) { o.Media = media; o.Multimodal.MaxTurnAttachmentBytes = 5 })
	r.sync(t, 2)
	oversized := jsonEvent(t, eventJSON("$huge", testUser, "m.room.message", `{"msgtype":"m.file","body":"large","url":"mxc://example.org/sample","info":{"size":900}}`))
	r.sync(t, 2, textEvent(t, "$ask", testUser, "read"), oversized, fileEvent(t, "$small", testUser), fileEvent(t, "$extra", testUser))
	if got := waitMessage(t, r)["body"].(string); !strings.Contains(got, "Skipped 2") {
		t.Fatalf("warning = %q", got)
	}
	turn := receive(t, r.rt.turns)
	if turn.Text != "read" || len(turn.Attachments) != 1 || downloads.Load() != 1 {
		t.Fatalf("turn = %+v, downloads = %d", turn, downloads.Load())
	}
}

func TestMediaTransferBudgetAndDefaultRedirectCheck(t *testing.T) {
	if transferTimeout(10<<20) <= 30*time.Second || transferTimeout(1<<62) != 10*time.Minute {
		t.Fatal("unexpected media timeout")
	}
	media := mediaForTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() == "127.0.0.1" {
			t.Fatal("private redirect reached transport")
		}
		http.Redirect(w, r, "http://127.0.0.1/private", http.StatusFound)
	})
	media.externalTransport = media.Client.Client.Transport
	if _, err := media.Download(t.Context(), "mxc://example.org/sample", 100); err == nil || !strings.Contains(err.Error(), "validate Matrix media redirect") {
		t.Fatalf("redirect error = %v", err)
	}
}
