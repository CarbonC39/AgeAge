// Package store persists instance state in SQLite and manages staged files.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

//go:embed schema.sql
var schema string

const schemaVersion = 4

var ErrNotFound = errors.New("record not found")

type Store struct {
	db             *sql.DB
	stagedDir      string
	maxPerRoom     atomic.Int64
	stagedMaxBytes atomic.Int64
	pinMu          sync.Mutex // Serializes file publication, link changes, and collection.
	pins           map[string]int
	streams        map[string]struct{}
}

func Open(dbPath, stagedDir string) (*Store, error) {
	var err error
	stagedDir, err = filepath.Abs(stagedDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(stagedDir, ".tmp"), 0700); err != nil {
		return nil, fmt.Errorf("create staging directory: %w", err)
	}
	s, err := openStore(dbPath, stagedDir, false)
	if err != nil {
		return nil, err
	}
	if err := s.initialize(context.Background()); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize store: %w", err), s.Close())
	}
	return s, nil
}

// OpenGCPreview opens an existing database read-only or previews an empty store.
func OpenGCPreview(dbPath, stagedDir string) (*Store, error) {
	stagedDir, err := filepath.Abs(stagedDir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		s := &Store{db: db, stagedDir: stagedDir, pins: make(map[string]int), streams: make(map[string]struct{})}
		s.SetRoomLogMaxPerRoom(0)
		s.SetStagedMaxBytes(512 << 20)
		if err := s.initialize(context.Background()); err != nil {
			return nil, errors.Join(err, s.Close())
		}
		return s, nil
	} else if err != nil {
		return nil, err
	}
	return openStore(dbPath, stagedDir, true)
}

func openStore(dbPath, stagedDir string, readOnly bool) (*Store, error) {
	dbPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: dbPath}
	params := url.Values{}
	for _, pragma := range []string{"busy_timeout(5000)", "foreign_keys(ON)"} {
		params.Add("_pragma", pragma)
	}
	if readOnly {
		params.Set("mode", "ro")
	} else {
		params.Add("_pragma", "auto_vacuum(INCREMENTAL)")
		params.Add("_pragma", "journal_mode(WAL)")
	}
	dsn.RawQuery = params.Encode()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, stagedDir: stagedDir, pins: make(map[string]int), streams: make(map[string]struct{})}
	s.SetRoomLogMaxPerRoom(0)
	s.SetStagedMaxBytes(512 << 20)
	return s, nil
}

func (s *Store) initialize(ctx context.Context) error {
	if err := s.transaction(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'schema_migrations' AND type = 'table')").Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, schema); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)", schemaVersion, now())
			return err
		}
		var version int
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
			return err
		}
		if version == 1 || version == 2 {
			// Legacy receipts had no room attribution. Rebuild from retained events.
			if _, err := tx.ExecContext(ctx, `
				DROP TABLE IF EXISTS room_event_receipts;
				CREATE TABLE room_event_receipts (event_id TEXT PRIMARY KEY, room_id TEXT NOT NULL);
				CREATE INDEX idx_room_event_receipts_room ON room_event_receipts(room_id);
				INSERT INTO room_event_receipts(event_id, room_id)
					SELECT event_id, room_id FROM room_log ORDER BY ingest_seq;
			`); err != nil {
				return err
			}
			version = 3
		}
		if version == 3 {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE sessions ADD COLUMN todos_json TEXT NOT NULL DEFAULT '[]'"); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)", schemaVersion, now())
			return err
		}
		if version != schemaVersion {
			return fmt.Errorf("unsupported schema version %d, expected %d", version, schemaVersion)
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_room_log_thread_seq ON room_log(room_id, thread_id, ingest_seq DESC)"); err != nil {
		return err
	}
	if err := s.reapUnready(ctx, &GCStats{}); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "UPDATE job_runs SET status = 'interrupted', finished_at = ? WHERE status = 'running'", now())
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// Timestamps written by the store are Unix milliseconds.
func now() int64 { return time.Now().UnixMilli() }

func (s *Store) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type scanner interface {
	Scan(...any) error
}

func collect[T any](rows *sql.Rows, err error, scan func(scanner) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]T, 0)
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, rows.Err()
}

func requireChanged(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

type Session struct {
	ID, RoomID, ThreadID, DisplayName     string
	IsActive                              bool
	ContextMD, OpenedPacksJSON, TodosJSON string
	ClearedAfterIngestSeq                 int64
	CreatedAt, UpdatedAt                  int64
}

const sessionColumns = "id, room_id, thread_id, display_name, is_active, context_md, opened_packs_json, todos_json, cleared_after_ingest_seq, created_at, updated_at"

func scanSession(row scanner) (Session, error) {
	var v Session
	err := row.Scan(&v.ID, &v.RoomID, &v.ThreadID, &v.DisplayName, &v.IsActive, &v.ContextMD,
		&v.OpenedPacksJSON, &v.TodosJSON, &v.ClearedAfterIngestSeq, &v.CreatedAt, &v.UpdatedAt)
	return v, err
}

func (s *Store) GetOrCreateActiveSession(ctx context.Context, roomID, threadID string) (Session, error) {
	var result Session
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = scanSession(tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE room_id = ? AND thread_id = ? AND is_active = 1", roomID, threadID))
		if errors.Is(err, sql.ErrNoRows) {
			result, err = insertSession(ctx, tx, roomID, threadID, "Default", true)
		}
		return err
	})
	return result, err
}

// CreateSession creates an inactive session in the given scope.
func (s *Store) CreateSession(ctx context.Context, roomID, threadID, displayName string) (Session, error) {
	return insertSession(ctx, s.db, roomID, threadID, displayName, false)
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func insertSession(ctx context.Context, db queryRower, roomID, threadID, name string, active bool) (Session, error) {
	ts := now()
	return scanSession(db.QueryRowContext(ctx, `INSERT INTO sessions
		(id, room_id, thread_id, display_name, is_active, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING `+sessionColumns, uuid.NewString(), roomID, threadID, name, active, ts, ts))
}

func (s *Store) ListSessions(ctx context.Context, roomID, threadID string) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE room_id = ? AND thread_id = ? ORDER BY created_at, id", roomID, threadID)
	return collect(rows, err, scanSession)
}

func (s *Store) FindSession(ctx context.Context, id string) (Session, bool, error) {
	v, err := scanSession(s.db.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return v, false, nil
	}
	return v, err == nil, err
}

func (s *Store) SwitchSession(ctx context.Context, roomID, threadID, id string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		ts := now()
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET is_active = 0, updated_at = ? WHERE room_id = ? AND thread_id = ? AND is_active = 1 AND id != ?", ts, roomID, threadID, id)
		if err != nil {
			return err
		}
		return requireChanged(tx.ExecContext(ctx, "UPDATE sessions SET is_active = 1, updated_at = ? WHERE room_id = ? AND thread_id = ? AND id = ?", ts, roomID, threadID, id))
	})
}

func (s *Store) SetSessionTodos(ctx context.Context, id, todosJSON string) error {
	return requireChanged(s.db.ExecContext(ctx, "UPDATE sessions SET todos_json = ?, updated_at = ? WHERE id = ?", todosJSON, now(), id))
}

func (s *Store) RemoveSession(ctx context.Context, id string) error {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := requireChanged(tx.ExecContext(ctx, "DELETE FROM sessions WHERE id = ?", id)); err != nil {
			return err
		}
		return markSessionFiles(ctx, tx, id)
	})
}

func (s *Store) ClearSession(ctx context.Context, id string) error {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := requireChanged(tx.ExecContext(ctx, `UPDATE sessions SET context_md = '', opened_packs_json = '[]', todos_json = '[]',
			cleared_after_ingest_seq = MAX(cleared_after_ingest_seq, COALESCE(
				(SELECT MAX(ingest_seq) FROM room_log WHERE room_id = sessions.room_id), 0)),
			updated_at = ? WHERE id = ?`, now(), id)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ?", id); err != nil {
			return err
		}
		return markSessionFiles(ctx, tx, id)
	})
}

func markSessionFiles(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE staged_files SET state = 'deleting' WHERE session_id = ? AND state = 'ready'
		AND ref NOT IN (SELECT ref FROM message_files)`, id)
	return err
}

func (s *Store) UpdateContextMD(ctx context.Context, id, markdown string) error {
	return requireChanged(s.db.ExecContext(ctx, "UPDATE sessions SET context_md = ?, updated_at = ? WHERE id = ?", markdown, now(), id))
}

func (s *Store) UpdateOpenedPacks(ctx context.Context, id, packsJSON string) error {
	return requireChanged(s.db.ExecContext(ctx, "UPDATE sessions SET opened_packs_json = ?, updated_at = ? WHERE id = ?", packsJSON, now(), id))
}

type Message struct {
	ID, Seq, CreatedAt            int64
	SessionID, TurnID, Kind, Role string
	PayloadJSON, EventID          string
	Refs                          []string // Staged file refs to link when writing the message.
}

const messageColumns = "id, session_id, seq, turn_id, kind, role, payload_json, event_id, created_at"

func scanMessage(row scanner, includeRefs bool) (Message, error) {
	var v Message
	var refs string
	fields := []any{&v.ID, &v.SessionID, &v.Seq, &v.TurnID, &v.Kind, &v.Role, &v.PayloadJSON, &v.EventID, &v.CreatedAt}
	if includeRefs {
		fields = append(fields, &refs)
	}
	err := row.Scan(fields...)
	if err == nil && includeRefs {
		err = json.Unmarshal([]byte(refs), &v.Refs)
	}
	return v, err
}

func insertMessage(ctx context.Context, tx *sql.Tx, v Message) (Message, error) {
	if v.CreatedAt == 0 {
		v.CreatedAt = now()
	}
	out, err := scanMessage(tx.QueryRowContext(ctx, `INSERT INTO messages
		(session_id, seq, turn_id, kind, role, payload_json, event_id, created_at)
		VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE session_id = ?), ?, ?, ?, ?, ?, ?)
		RETURNING `+messageColumns, v.SessionID, v.SessionID, v.TurnID, v.Kind, v.Role, v.PayloadJSON, v.EventID, v.CreatedAt), false)
	if err != nil {
		return Message{}, err
	}
	if err := linkMessageFiles(ctx, tx, out.ID, v.Refs); err != nil {
		return Message{}, err
	}
	out.Refs = v.Refs
	return out, nil
}

func (s *Store) AppendMessage(ctx context.Context, msg Message) (Message, error) {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	var out Message
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = insertMessage(ctx, tx, msg)
		return err
	})
	return out, err
}

func (s *Store) ListMessages(ctx context.Context, sessionID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+messageColumns+`,
		(SELECT json_group_array(ref) FROM (SELECT ref FROM message_files WHERE message_id = messages.id ORDER BY ref))
		FROM messages WHERE session_id = ? ORDER BY seq`, sessionID)
	return collect(rows, err, func(row scanner) (Message, error) { return scanMessage(row, true) })
}

func (s *Store) DeleteTurn(ctx context.Context, sessionID, turnID string) error {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		refs, err := tx.QueryContext(ctx, `SELECT DISTINCT f.ref FROM message_files f JOIN messages m ON m.id = f.message_id
			WHERE m.session_id = ? AND m.turn_id = ?`, sessionID, turnID)
		linked, err := collect(refs, err, func(row scanner) (string, error) {
			var ref string
			err := row.Scan(&ref)
			return ref, err
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ? AND turn_id = ?", sessionID, turnID); err != nil {
			return err
		}
		return markUnreferencedToolOutputs(ctx, tx, linked)
	})
}

// ReplaceMessagesForCompaction replaces history in the supplied order. An existing
// message ID carries forward its links, and Refs adds explicit links to the replacement.
func (s *Store) ReplaceMessagesForCompaction(ctx context.Context, sessionID string, messages []Message) error {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id = ?)", sessionID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		linkRows, err := tx.QueryContext(ctx, `SELECT m.id, f.ref FROM messages m LEFT JOIN message_files f ON f.message_id = m.id
			WHERE m.session_id = ? ORDER BY m.id, f.ref`, sessionID)
		type link struct {
			id  int64
			ref sql.NullString
		}
		links, err := collect(linkRows, err, func(row scanner) (link, error) {
			var entry link
			err := row.Scan(&entry.id, &entry.ref)
			return entry, err
		})
		if err != nil {
			return err
		}
		oldRefs := make(map[int64][]string)
		for _, entry := range links {
			if _, ok := oldRefs[entry.id]; !ok {
				oldRefs[entry.id] = nil
			}
			if entry.ref.Valid {
				oldRefs[entry.id] = append(oldRefs[entry.id], entry.ref.String)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ?", sessionID); err != nil {
			return err
		}
		for _, msg := range messages {
			msg.SessionID = sessionID
			if msg.ID != 0 {
				refs, ok := oldRefs[msg.ID]
				if !ok {
					return fmt.Errorf("message %d in session %s: %w", msg.ID, sessionID, ErrNotFound)
				}
				msg.Refs = append(append([]string(nil), refs...), msg.Refs...)
			}
			if _, err := insertMessage(ctx, tx, msg); err != nil {
				return err
			}
		}
		for _, refs := range oldRefs {
			if err := markUnreferencedToolOutputs(ctx, tx, refs); err != nil {
				return err
			}
		}
		return nil
	})
}

func markUnreferencedToolOutputs(ctx context.Context, tx *sql.Tx, refs []string) error {
	for _, ref := range refs {
		if _, err := tx.ExecContext(ctx, `UPDATE staged_files SET state = 'deleting' WHERE ref = ?
			AND kind = 'tool_output' AND state = 'ready' AND ref NOT IN (SELECT ref FROM message_files)`, ref); err != nil {
			return err
		}
	}
	return nil
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func validFileName(name string) bool {
	return name != "" && name != "." && name != ".." && name != ".tmp" && !strings.ContainsAny(name, "/\\\x00")
}

func (s *Store) ActiveSessionPacks(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT opened_packs_json FROM sessions WHERE is_active=1")
	return collect(rows, err, func(row scanner) (string, error) {
		var packs string
		err := row.Scan(&packs)
		return packs, err
	})
}
