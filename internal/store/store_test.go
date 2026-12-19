package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T) (*Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	db, staged := filepath.Join(dir, "db ?#%25.sqlite"), filepath.Join(dir, "staged")
	s, err := Open(db, staged)
	must(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s, db, staged
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sessionFor(t *testing.T, s *Store, room string) Session {
	t.Helper()
	session, err := s.GetOrCreateActiveSession(context.Background(), room, "")
	must(t, err)
	return session
}

func stage(t *testing.T, s *Store, id, kind string) StagedFile {
	t.Helper()
	file, err := s.StageStream(context.Background(), id, kind, "sample.txt", "", strings.NewReader("data"), 4)
	must(t, err)
	return file
}

func TestStoreSchemaAndSessions(t *testing.T) {
	s, _, _ := openTestStore(t)
	ctx := t.Context()
	schemaDoc, err := os.ReadFile("../../docs/v3/storage.sql")
	must(t, err)
	if !bytes.Equal(schemaDoc, []byte(schema)) {
		t.Fatal("documented and embedded schemas differ")
	}
	pragmas := map[string]string{"journal_mode": "wal", "auto_vacuum": "2", "busy_timeout": "5000", "foreign_keys": "1"}
	for round := 0; round < 2; round++ {
		for pragma, want := range pragmas {
			var got string
			must(t, s.db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got))
			if got != want {
				t.Fatalf("PRAGMA %s got %q, want %q", pragma, got, want)
			}
		}
		// Force the next round to use a fresh connection.
		s.db.SetMaxIdleConns(0)
	}
	if s.db.Stats().MaxOpenConnections != 1 {
		t.Fatal("store permits multiple SQLite connections")
	}
	var wg sync.WaitGroup
	ids := make(chan string, 24)
	for range cap(ids) {
		wg.Go(func() {
			session, err := s.GetOrCreateActiveSession(ctx, "room", "")
			if err != nil {
				t.Error(err)
			}
			ids <- session.ID
		})
	}
	wg.Wait()
	close(ids)
	active := sessionFor(t, s, "room")
	for id := range ids {
		if id != active.ID {
			t.Fatal("concurrent access created multiple active sessions")
		}
	}
	thread, err := s.GetOrCreateActiveSession(ctx, "room", "thread")
	must(t, err)
	if thread.ID == active.ID {
		t.Fatal("thread has the room's active session")
	}
	second, err := s.CreateSession(ctx, "room", "", "Second")
	must(t, err)
	if _, err := s.db.ExecContext(ctx, "UPDATE sessions SET is_active = 1 WHERE id = ?", second.ID); err == nil {
		t.Fatal("partial unique index allowed a second active session")
	}
	if err := s.SwitchSession(ctx, "room", "", thread.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-thread switch error = %v", err)
	}
	if got := sessionFor(t, s, "room"); got.ID != active.ID {
		t.Fatal("failed switch changed active session")
	}
	must(t, s.SwitchSession(ctx, "room", "", second.ID))
	must(t, s.UpdateContextMD(ctx, second.ID, "context"))
	must(t, s.UpdateOpenedPacks(ctx, second.ID, `["web"]`))
	current, found, err := s.FindSession(ctx, second.ID)
	must(t, err)
	if !found || !current.IsActive || current.ContextMD != "context" || current.OpenedPacksJSON != `["web"]` {
		t.Fatalf("unexpected session %+v", current)
	}
	sessions, err := s.ListSessions(ctx, "room", "")
	must(t, err)
	if len(sessions) != 2 {
		t.Fatalf("unexpected sessions %+v", sessions)
	}
	must(t, s.RemoveSession(ctx, second.ID))
	if _, found, err := s.FindSession(ctx, second.ID); found || err != nil {
		t.Fatalf("removed session lookup: found %t, error %v", found, err)
	}
}

func TestMessagesAndCompaction(t *testing.T) {
	s, _, _ := openTestStore(t)
	ctx := t.Context()
	session := sessionFor(t, s, "room")
	kept := stage(t, s, session.ID, "tool_output")
	dropped := stage(t, s, session.ID, "tool_output")
	upload := stage(t, s, session.ID, "upload")
	keep, err := s.AppendMessage(ctx, Message{SessionID: session.ID, TurnID: "turn-a", Kind: "resource",
		Role: "tool", PayloadJSON: "{}", Refs: []string{kept.Ref}})
	must(t, err)
	drop, err := s.AppendMessage(ctx, Message{SessionID: session.ID, TurnID: "turn-b", Kind: "tool_result",
		Role: "tool", PayloadJSON: "{}"})
	must(t, err)
	must(t, s.LinkMessageFiles(ctx, drop.ID, []string{dropped.Ref, upload.Ref, dropped.Ref}))
	if keep.Seq != 1 || drop.Seq != 2 || drop.TurnID != "turn-b" || drop.Kind != "tool_result" {
		t.Fatalf("unexpected messages %+v and %+v", keep, drop)
	}
	invalid := Message{SessionID: session.ID, TurnID: "turn-c", Kind: "invalid", Role: "user", PayloadJSON: "{}"}
	if _, err := s.AppendMessage(ctx, invalid); err == nil {
		t.Fatal("invalid message kind accepted")
	}
	if err := s.ReplaceMessagesForCompaction(ctx, session.ID, []Message{keep, invalid}); err == nil {
		t.Fatal("invalid compaction committed")
	}
	before, err := s.ListMessages(ctx, session.ID)
	must(t, err)
	if len(before) != 2 || before[0].ID != keep.ID || before[1].ID != drop.ID {
		t.Fatalf("compaction rollback lost history: %+v", before)
	}
	must(t, s.ReplaceMessagesForCompaction(ctx, session.ID, []Message{
		{TurnID: "summary", Kind: "summary", Role: "system", PayloadJSON: "{}"}, keep,
	}))
	after, err := s.ListMessages(ctx, session.ID)
	must(t, err)
	if len(after) != 2 || after[0].Kind != "summary" || after[1].Seq != 2 {
		t.Fatalf("compacted history = %+v", after)
	}
	var ref string
	must(t, s.db.QueryRowContext(ctx, "SELECT ref FROM message_files WHERE message_id = ?", after[1].ID).Scan(&ref))
	if ref != kept.Ref {
		t.Fatalf("compaction lost retained ref: %q", ref)
	}
	stats, err := s.GC(ctx, -1, 0)
	must(t, err)
	if stats.FilesRemoved != 1 {
		t.Fatalf("GC after compaction = %+v", stats)
	}
	for _, file := range []StagedFile{kept, upload} {
		_, err := os.Stat(file.Path)
		must(t, err)
	}
	must(t, s.DeleteTurn(ctx, session.ID, "turn-a"))
	must(t, s.ClearSession(ctx, session.ID))
	stats, err = s.GC(ctx, -1, 0)
	must(t, err)
	if stats.FilesRemoved != 2 {
		t.Fatalf("GC after clear = %+v", stats)
	}
}

func TestStagingPublishOwnershipAndCollection(t *testing.T) {
	s, _, stagedDir := openTestStore(t)
	ctx := t.Context()
	id := sessionFor(t, s, "room").ID
	other := sessionFor(t, s, "other").ID
	reader, writer := io.Pipe()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		_, err := s.StageStream(ctx, id, "upload", "slow", "", reader, 4)
		done <- err
	}()
	_, err := io.WriteString(writer, "ab")
	must(t, err)
	entries, err := os.ReadDir(stagedDir)
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != ".tmp" {
		t.Fatalf("partial stream was published: %v", entries)
	}
	temps, err := os.ReadDir(filepath.Join(stagedDir, ".tmp"))
	must(t, err)
	if len(temps) != 1 {
		t.Fatalf("temporary stream count = %d", len(temps))
	}
	old := time.Now().Add(-2 * tempGracePeriod)
	must(t, os.Chtimes(filepath.Join(stagedDir, ".tmp", temps[0].Name()), old, old))
	stats, err := s.GC(ctx, -1, 0)
	must(t, err)
	if stats.TempRemoved != 0 {
		t.Fatal("GC removed active temp file")
	}
	must(t, writer.Close())
	must(t, <-done)
	entries, err = os.ReadDir(stagedDir)
	must(t, err)
	if len(entries) != 2 {
		t.Fatalf("stream did not publish: %v", entries)
	}
	if _, err := s.StageStream(ctx, id, "upload", "", "", strings.NewReader("oversized"), 4); !errors.Is(err, ErrStagedTooLarge) {
		t.Fatalf("oversize error = %v", err)
	}
	upload := stage(t, s, id, "upload")
	output := stage(t, s, id, "tool_output")
	pinned := stage(t, s, id, "tool_output")
	if _, _, err := s.OpenStaged(ctx, other, upload.Ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-session open error = %v", err)
	}
	file, meta, err := s.OpenStaged(ctx, id, upload.Ref)
	must(t, err)
	content, err := io.ReadAll(file)
	must(t, err)
	must(t, file.Close())
	if string(content) != "data" || meta.State != "ready" || meta.MIME != "application/octet-stream" {
		t.Fatalf("published file = %q %+v", content, meta)
	}
	msg, err := s.AppendMessage(ctx, Message{SessionID: other, TurnID: "turn", Kind: "user_input", Role: "user", PayloadJSON: "{}"})
	must(t, err)
	if err := s.LinkMessageFiles(ctx, msg.ID, []string{upload.Ref}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-session link error = %v", err)
	}
	_, err = s.AppendMessage(ctx, Message{SessionID: id, TurnID: "turn", Kind: "resource", Role: "user",
		PayloadJSON: "{}", Refs: []string{upload.Ref}})
	must(t, err)
	s.Pin(pinned.Ref)
	s.Pin(pinned.Ref)
	s.Unpin(pinned.Ref)
	stats, err = s.GC(ctx, 10, 0)
	must(t, err)
	if stats.FilesRemoved != 1 {
		t.Fatalf("quota GC = %+v", stats)
	}
	if _, err := os.Stat(output.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tool output survived quota GC: %v", err)
	}
	stats, err = s.GC(ctx, 0, 0)
	must(t, err)
	if stats.FilesRemoved != 1 {
		t.Fatalf("GC with protected refs = %+v", stats)
	}
	for _, protected := range []StagedFile{pinned, upload} {
		_, err := os.Stat(protected.Path)
		must(t, err)
	}
	must(t, s.RemoveSession(ctx, id))
	_, err = s.GC(ctx, 0, 0)
	must(t, err)
	_, err = os.Stat(pinned.Path)
	must(t, err)
	s.Unpin(pinned.Ref)
	stats, err = s.GC(ctx, 0, 0)
	must(t, err)
	if stats.FilesRemoved != 1 {
		t.Fatalf("GC after unpin = %+v", stats)
	}
}

func TestStagingRecoveryAndVacuum(t *testing.T) {
	s, db, staged := openTestStore(t)
	ctx := t.Context()
	id := sessionFor(t, s, "room").ID
	for _, state := range []string{"pending", "deleting"} {
		f := stage(t, s, id, "upload")
		_, err := s.db.ExecContext(ctx, "UPDATE staged_files SET state = ? WHERE ref = ?", state, f.Ref)
		must(t, err)
		if _, _, err := s.OpenStaged(ctx, id, f.Ref); !errors.Is(err, ErrNotFound) {
			t.Fatalf("opened unready file: %v", err)
		}
	}
	must(t, s.Close())
	reopened, err := Open(db, staged)
	must(t, err)
	defer reopened.Close()
	var files int
	must(t, reopened.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM staged_files").Scan(&files))
	if files != 0 {
		t.Fatalf("startup left %d unready records", files)
	}
	entries, err := os.ReadDir(staged)
	must(t, err)
	if len(entries) != 1 {
		t.Fatalf("startup left unready disk files: %v", entries)
	}
	orphan := filepath.Join(staged, "orphan")
	temp := filepath.Join(staged, ".tmp", "old")
	must(t, os.WriteFile(orphan, []byte("orphan"), 0600))
	must(t, os.WriteFile(temp, nil, 0600))
	old := time.Now().Add(-2 * tempGracePeriod)
	must(t, os.Chtimes(temp, old, old))
	_, err = reopened.AppendMessage(ctx, Message{SessionID: id, TurnID: "large", Kind: "assistant",
		Role: "assistant", PayloadJSON: strings.Repeat("x", 1<<20)})
	must(t, err)
	must(t, reopened.DeleteTurn(ctx, id, "large"))
	var before, after int
	must(t, reopened.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&before))
	stats, err := reopened.GC(ctx, -1, 1)
	must(t, err)
	must(t, reopened.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&after))
	if stats.OrphansRemoved != 1 || stats.TempRemoved != 1 || after >= before {
		t.Fatalf("GC = %+v, pages before %d and after %d", stats, before, after)
	}
}

func TestRoomLogSyncAndClear(t *testing.T) {
	s, _, _ := openTestStore(t)
	ctx := t.Context()
	id := sessionFor(t, s, "room").ID
	first := RoomLogEvent{EventID: "first", RoomID: "room", SenderID: "sender", TrustRole: "trigger", Body: "MIXED \u4f60\u597d"}
	second := RoomLogEvent{EventID: "second", RoomID: "room", ThreadID: "thread", SenderID: "other", TrustRole: "observed", Body: "thread"}
	inserted, err := s.CommitSyncBatch(ctx, "account", "next", map[string]string{"room": "old"}, map[string]string{"room": `{"name":"room"}`}, []RoomLogEvent{first, first, second})
	must(t, err)
	if len(inserted) != 2 || inserted[0].IngestSeq >= inserted[1].IngestSeq {
		t.Fatalf("inserted = %+v", inserted)
	}
	for _, term := range []string{"mixed", "\u4f60", "\u4f60\u597d"} {
		found, err := s.QueryRoomLog(ctx, "room", "", "sender", term, 0, 1)
		must(t, err)
		if len(found) != 1 || found[0].EventID != first.EventID {
			t.Fatalf("substring %q returned %+v", term, found)
		}
	}
	if err := s.ApplyEdit(ctx, "room", first.EventID, "other", "forged"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other sender's edit error = %v", err)
	}
	must(t, s.ApplyEdit(ctx, "room", first.EventID, "sender", "edited"))
	event, found, err := s.GetRoomEvent(ctx, "room", first.EventID)
	must(t, err)
	if !found || event.Body != "edited" {
		t.Fatalf("edited event = %+v", event)
	}
	must(t, s.ApplyRedaction(ctx, "room", first.EventID))
	event, found, err = s.GetRoomEvent(ctx, "room", first.EventID)
	must(t, err)
	if !found || !event.Redacted || event.Body != "" {
		t.Fatalf("redacted event = %+v", event)
	}
	if err := s.ApplyEdit(ctx, "room", first.EventID, "sender", "resurrect"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("edit of redacted event error = %v", err)
	}
	must(t, s.ClearSession(ctx, id))
	current, _, err := s.FindSession(ctx, id)
	must(t, err)
	if current.ClearedAfterIngestSeq != inserted[1].IngestSeq {
		t.Fatalf("clear watermark = %d", current.ClearedAfterIngestSeq)
	}
	bad := RoomLogEvent{EventID: "bad", RoomID: "room", TrustRole: "unknown"}
	if _, err := s.CommitSyncBatch(ctx, "account", "broken", nil, nil, []RoomLogEvent{bad}); err == nil {
		t.Fatal("invalid event committed")
	}
	since, prev, meta, err := s.GetSyncState(ctx, "account")
	must(t, err)
	if since != "next" || prev["room"] != "old" || meta["room"] != `{"name":"room"}` {
		t.Fatalf("sync state = %q, %v, %v", since, prev, meta)
	}
	s.SetRoomLogMaxPerRoom(1)
	third := RoomLogEvent{EventID: "third", RoomID: "room", ThreadID: "thread", TrustRole: "trigger"}
	inserted, err = s.CommitSyncBatch(ctx, "account", "next2", nil, nil, []RoomLogEvent{first, third})
	must(t, err)
	if len(inserted) != 1 || inserted[0].EventID != "third" {
		t.Fatalf("newly inserted = %+v", inserted)
	}
	history, err := s.QueryRoomLog(ctx, "room", "thread", "", "", current.ClearedAfterIngestSeq, 10)
	must(t, err)
	if len(history) != 1 || history[0].EventID != "third" {
		t.Fatalf("history since clear = %+v", history)
	}
	history, err = s.QueryRoomLog(ctx, "room", "", "", "", 0, 10)
	must(t, err)
	if len(history) != 1 || history[0].EventID != "third" {
		t.Fatalf("pruned history = %+v", history)
	}
}

func TestJobsClaimAndCrashRecovery(t *testing.T) {
	s, db, staged := openTestStore(t)
	ctx := t.Context()
	j, err := s.CreateJob(ctx, Job{Name: "digest", Enabled: true, ScheduleKind: "once", TargetKind: "task", NextRunAt: 50})
	must(t, err)
	due, err := s.DueJobs(ctx, 50)
	must(t, err)
	if len(due) != 1 || due[0].ID != j.ID {
		t.Fatalf("due jobs = %+v", due)
	}
	var wg sync.WaitGroup
	runs := make(chan JobRun, 12)
	for i := range cap(runs) {
		wg.Go(func() {
			run, claimed, err := s.ClaimJobRun(ctx, j.ID, 50, fmt.Sprint(i))
			if err != nil {
				t.Error(err)
			}
			if claimed {
				runs <- run
			}
		})
	}
	wg.Wait()
	close(runs)
	if len(runs) != 1 {
		t.Fatalf("concurrent claims = %d", len(runs))
	}
	run := <-runs
	if _, claimed, err := s.ClaimJobRun(ctx, j.ID, 60, ""); claimed || err != nil {
		t.Fatalf("reentrant job claim = %t (%v)", claimed, err)
	}
	must(t, s.FinishJobRun(ctx, run.ID, "succeeded", "output", ""))
	if _, claimed, err := s.ClaimJobRun(ctx, j.ID, 50, ""); claimed || err != nil {
		t.Fatalf("duplicate completed claim = %t (%v)", claimed, err)
	}
	if _, claimed, err := s.ClaimJobRun(ctx, j.ID, 60, "second"); !claimed || err != nil {
		t.Fatalf("second claim = %t (%v)", claimed, err)
	}
	must(t, s.Close())
	reopened, err := Open(db, staged)
	must(t, err)
	defer reopened.Close()
	history, err := reopened.ListJobRuns(ctx, j.ID, 2)
	must(t, err)
	if len(history) != 2 || history[0].Status != "interrupted" || history[0].FinishedAt == 0 || history[1].Output != "output" {
		t.Fatalf("run history = %+v", history)
	}
	j.Enabled = false
	must(t, reopened.UpdateJob(ctx, j))
	due, err = reopened.DueJobs(ctx, 100)
	must(t, err)
	if len(due) != 0 {
		t.Fatalf("paused jobs were due: %+v", due)
	}
	jobs, err := reopened.ListJobs(ctx)
	must(t, err)
	if len(jobs) != 1 || jobs[0].Enabled {
		t.Fatalf("job list = %+v", jobs)
	}
	must(t, reopened.DeleteJob(ctx, j.ID))
	history, err = reopened.ListJobRuns(ctx, j.ID, 1)
	must(t, err)
	if len(history) != 0 {
		t.Fatalf("job runs survived deletion: %+v", history)
	}
}

func TestStageQuotaAndTTL(t *testing.T) {
	s, _, _ := openTestStore(t)
	ctx := t.Context()
	id := sessionFor(t, s, "room").ID
	pinned := stage(t, s, id, "upload")
	spare := stage(t, s, id, "tool_output")
	s.Pin(pinned.Ref)
	defer s.Unpin(pinned.Ref)
	s.SetStagedMaxBytes(8)
	if _, err := s.StageStream(ctx, id, "upload", "", "", strings.NewReader("12345"), 5); !errors.Is(err, ErrStagedQuota) {
		t.Fatalf("quota admission error = %v", err)
	}
	if _, err := os.Stat(spare.Path); err != nil {
		t.Fatalf("failed admission removed an existing file: %v", err)
	}
	replacement := stage(t, s, id, "upload")
	if _, err := os.Stat(spare.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quota admission did not evict the tool output: %v", err)
	}
	s.SetStagedMaxBytes(12)
	live := stage(t, s, id, "tool_output")
	_, err := s.db.ExecContext(ctx, "UPDATE staged_files SET last_accessed_at = ? WHERE ref = ?",
		time.Now().AddDate(0, 0, -2).UnixMilli(), replacement.Ref)
	must(t, err)
	stats, err := s.GC(ctx, 8, 1)
	must(t, err)
	if stats.FilesRemoved != 1 {
		t.Fatalf("expired file should satisfy quota alone: %+v", stats)
	}
	_, err = os.Stat(live.Path)
	must(t, err)
	if _, err := os.Stat(replacement.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired upload was retained: %v", err)
	}
}

func TestSyncMutationReplayAndReceiptRetention(t *testing.T) {
	db, _, _ := openTestStore(t)
	db.SetRoomLogMaxPerRoom(2)
	ctx := t.Context()
	edit := RoomLogMutation{EventID: "edit", RoomID: "room", TargetID: "target", SenderID: "sender", Body: "updated"}
	if _, err := db.CommitSyncBatch(ctx, "account", "first", nil, nil, nil, edit); err != nil {
		t.Fatal(err)
	}
	event := RoomLogEvent{EventID: "target", RoomID: "room", SenderID: "sender", TrustRole: "trigger", Body: "before"}
	got, err := db.CommitSyncBatch(ctx, "account", "second", nil, nil, []RoomLogEvent{event}, edit)
	if err != nil || len(got) != 1 || got[0].Body != "updated" {
		t.Fatalf("insert: %+v, %v", got, err)
	}
	event.EventID = ""
	if _, err := db.CommitSyncBatch(ctx, "account", "invalid", nil, nil, []RoomLogEvent{event}); err == nil {
		t.Fatal("accepted empty event ID")
	}
	for _, id := range []string{"one", "two", "three", "four", "five", "six"} {
		event.EventID = id
		if _, err := db.CommitSyncBatch(ctx, "account", id, nil, nil, []RoomLogEvent{event}); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := db.db.QueryRowContext(ctx, "SELECT count(*) FROM room_event_receipts").Scan(&count); err != nil || count != 4 {
		t.Fatalf("receipts=%d err=%v", count, err)
	}
}

func TestGCPreviewInitializationAndDeleteTurn(t *testing.T) {
	preview, err := OpenGCPreview(filepath.Join(t.TempDir(), "missing.db"), ".")
	if err != nil {
		t.Fatal(err)
	}
	defer preview.Close()
	if preview.pins == nil || preview.streams == nil || !filepath.IsAbs(preview.stagedDir) {
		t.Fatal("preview store is missing staging initialization")
	}
	db, _, _ := openTestStore(t)
	session := sessionFor(t, db, "room")
	file := stage(t, db, session.ID, "tool_output")
	_, err = db.AppendMessage(t.Context(), Message{SessionID: session.ID, TurnID: "turn", Kind: "tool_result", Role: "tool", PayloadJSON: "{}", Refs: []string{file.Ref}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteTurn(t.Context(), session.ID, "turn"); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.db.QueryRow("SELECT state FROM staged_files WHERE ref = ?", file.Ref).Scan(&state); err != nil || state != "deleting" {
		t.Fatalf("state=%s err=%v", state, err)
	}
}

func TestRoomReceiptMigrationFromV2(t *testing.T) {
	db, path, staged := openTestStore(t)
	ctx := t.Context()
	event := RoomLogEvent{EventID: "retained", RoomID: "room", TrustRole: "observed"}
	_, err := db.CommitSyncBatch(ctx, "account", "one", nil, nil, []RoomLogEvent{event})
	must(t, err)
	_, err = db.db.ExecContext(ctx, `
		DROP TABLE room_event_receipts;
		CREATE TABLE room_event_receipts(event_id TEXT PRIMARY KEY);
		INSERT INTO room_event_receipts VALUES ('retained'), ('expired');
		ALTER TABLE sessions DROP COLUMN todos_json;
		UPDATE schema_migrations SET version=2;
	`)
	must(t, err)
	must(t, db.Close())
	migrated, err := Open(path, staged)
	must(t, err)
	defer migrated.Close()
	got, err := migrated.CommitSyncBatch(ctx, "account", "two", nil, nil, []RoomLogEvent{event})
	must(t, err)
	if len(got) != 0 {
		t.Fatal("retained event replayed after migration")
	}
	var count int
	must(t, migrated.db.QueryRowContext(ctx, "SELECT count(*) FROM room_event_receipts").Scan(&count))
	if count != 1 {
		t.Fatalf("migrated receipts=%d", count)
	}
}

func TestSessionTodosMigrationAndClear(t *testing.T) {
	db, path, staged := openTestStore(t)
	ctx := t.Context()
	session := sessionFor(t, db, "room")
	_, err := db.db.ExecContext(ctx, "ALTER TABLE sessions DROP COLUMN todos_json; UPDATE schema_migrations SET version = 3")
	must(t, err)
	must(t, db.Close())

	db, err = Open(path, staged)
	must(t, err)
	defer db.Close()
	check := func(want string) {
		t.Helper()
		got, found, err := db.FindSession(ctx, session.ID)
		must(t, err)
		if !found || got.TodosJSON != want {
			t.Fatalf("found=%v todos=%q, want %q", found, got.TodosJSON, want)
		}
	}
	check("[]")
	const plan = `[{"task":"Review","status":"pending"}]`
	must(t, db.SetSessionTodos(ctx, session.ID, plan))
	check(plan)
	must(t, db.ClearSession(ctx, session.ID))
	check("[]")
	must(t, db.SetSessionTodos(ctx, session.ID, plan))
	must(t, db.RemoveSession(ctx, session.ID))
	_, found, err := db.FindSession(ctx, session.ID)
	must(t, err)
	if found {
		t.Fatal("removed session still exists")
	}
}
