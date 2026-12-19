package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"

	"modernc.org/sqlite"
)

type RoomLogEvent struct {
	IngestSeq, OriginTS                   int64
	EventID, RoomID, ThreadID             string
	SenderID, SenderName, TrustRole, Body string
	MetaJSON                              string
	Redacted                              bool
}

const roomLogColumns = "ingest_seq, event_id, room_id, thread_id, sender_id, sender_name, trust_role, body, meta_json, origin_ts, redacted"

// RoomLogMutation describes a timeline edit or redaction to commit with its sync batch.
type RoomLogMutation struct {
	EventID, RoomID, TargetID, SenderID, Body string
	MetaJSON                                  string
	Redact                                    bool
}

func scanRoomLog(row scanner) (RoomLogEvent, error) {
	var v RoomLogEvent
	err := row.Scan(&v.IngestSeq, &v.EventID, &v.RoomID, &v.ThreadID, &v.SenderID, &v.SenderName, &v.TrustRole,
		&v.Body, &v.MetaJSON, &v.OriginTS, &v.Redacted)
	return v, err
}

func (s *Store) SetRoomLogMaxPerRoom(limit int) {
	if limit <= 0 {
		limit = 10000
	}
	s.maxPerRoom.Store(int64(limit))
}

func (s *Store) CommitSyncBatch(ctx context.Context, accountKey, nextBatch string, prevBatches, roomMeta map[string]string, events []RoomLogEvent, mutations ...RoomLogMutation) ([]RoomLogEvent, error) {
	inserted := make([]RoomLogEvent, 0)
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		ts := now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_state(account_key, since_token, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(account_key, room_id) DO UPDATE SET since_token = excluded.since_token, updated_at = excluded.updated_at`, accountKey, nextBatch, ts); err != nil {
			return err
		}
		for room, token := range prevBatches {
			if room == "" {
				return errors.New("a pagination token requires a room ID")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO sync_state(account_key, room_id, prev_batch, updated_at) VALUES (?, ?, ?, ?)
				ON CONFLICT(account_key, room_id) DO UPDATE SET prev_batch = excluded.prev_batch, updated_at = excluded.updated_at`,
				accountKey, room, token, ts); err != nil {
				return err
			}
		}
		for room, meta := range roomMeta {
			if room == "" {
				return errors.New("room metadata requires a room ID")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO sync_state(account_key, room_id, room_meta_json, updated_at) VALUES (?, ?, ?, ?)
				ON CONFLICT(account_key, room_id) DO UPDATE SET room_meta_json = excluded.room_meta_json, updated_at = excluded.updated_at`,
				accountKey, room, meta, ts); err != nil {
				return err
			}
		}
		touched := make(map[string]bool)
		insertedIndex := make(map[string]int)
		for _, event := range events {
			event.MetaJSON = defaultString(event.MetaJSON, "{}")
			if event.Redacted {
				event.Body = ""
				event.MetaJSON = "{}"
			}
			// Validate the check constraint before INSERT OR IGNORE handles duplicate IDs.
			switch event.TrustRole {
			case "admin", "trigger", "observed", "bot":
			default:
				return errors.New("invalid room log trust role")
			}
			fresh, err := recordRoomEvent(ctx, tx, event.RoomID, event.EventID)
			if err != nil {
				return err
			}
			if !fresh {
				if event.Redacted {
					err = applyRedaction(ctx, tx, event.RoomID, event.EventID)
					if j, ok := insertedIndex[event.EventID]; err == nil && ok {
						inserted[j].Redacted = true
						inserted[j].Body, inserted[j].MetaJSON = "", "{}"
					}
					if err != nil && !errors.Is(err, ErrNotFound) {
						return err
					}
				}
				continue
			}
			err = tx.QueryRowContext(ctx, `INSERT INTO room_log
				(event_id, room_id, thread_id, sender_id, sender_name, trust_role, body, meta_json, origin_ts, redacted)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING ingest_seq`,
				event.EventID, event.RoomID, event.ThreadID, event.SenderID, event.SenderName, event.TrustRole,
				event.Body, event.MetaJSON, event.OriginTS, event.Redacted).Scan(&event.IngestSeq)
			if err != nil {
				return err
			}
			insertedIndex[event.EventID] = len(inserted)
			inserted = append(inserted, event)
			touched[event.RoomID] = true
		}
		for _, mutation := range mutations {
			fresh, err := recordRoomEvent(ctx, tx, mutation.RoomID, mutation.EventID)
			if err != nil {
				return err
			}
			if !fresh {
				continue
			}
			if mutation.Redact {
				err = applyRedaction(ctx, tx, mutation.RoomID, mutation.TargetID)
			} else {
				err = applyEdit(ctx, tx, mutation.RoomID, mutation.TargetID, mutation.SenderID, mutation.Body, mutation.MetaJSON)
			}
			if errors.Is(err, ErrNotFound) {
				if _, err := tx.ExecContext(ctx, "DELETE FROM room_event_receipts WHERE event_id = ?", mutation.EventID); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			touched[mutation.RoomID] = true
			if j, ok := insertedIndex[mutation.TargetID]; ok {
				if mutation.Redact {
					inserted[j].Redacted = true
					inserted[j].Body, inserted[j].MetaJSON = "", "{}"
				} else {
					inserted[j].Body = mutation.Body
					inserted[j].MetaJSON = defaultString(mutation.MetaJSON, inserted[j].MetaJSON)
				}
			}
		}
		maxPerRoom := s.maxPerRoom.Load()
		for room := range touched {
			if _, err := tx.ExecContext(ctx, `DELETE FROM room_log WHERE room_id = ? AND ingest_seq <=
				(SELECT ingest_seq FROM room_log WHERE room_id = ? ORDER BY ingest_seq DESC LIMIT 1 OFFSET ?)`,
				room, room, maxPerRoom); err != nil {
				return err
			}
			// Keep a replay window beyond the visible log, including recent mutations.
			if _, err := tx.ExecContext(ctx, `DELETE FROM room_event_receipts WHERE room_id = ? AND rowid <=
				(SELECT rowid FROM room_event_receipts WHERE room_id = ? ORDER BY rowid DESC LIMIT 1 OFFSET ?)
				AND event_id NOT IN (SELECT event_id FROM room_log WHERE room_id = ?)`, room, room, maxPerRoom*2, room); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

func recordRoomEvent(ctx context.Context, tx *sql.Tx, roomID, eventID string) (bool, error) {
	if eventID == "" {
		return false, errors.New("room event ID is required")
	}
	result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO room_event_receipts(event_id, room_id) VALUES (?, ?)", eventID, roomID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

// SQLite's built-in lower only folds ASCII. Keep Unicode substring matching
// while filtering before SQLite copies full messages and attachment metadata out.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ageage_contains", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		body, _ := args[0].(string)
		term, _ := args[1].(string)
		if strings.Contains(strings.ToLower(body), term) {
			return int64(1), nil
		}
		return int64(0), nil
	})
}

type RoomLogQuery struct {
	RoomID, ThreadID, Sender, Query, EventID string
	AllThreads                               bool
	AfterSeq, BeforeSeq                      int64
	Limit                                    int
}

// QueryRoomLog preserves the room-wide semantics of an empty thread filter.
func (s *Store) QueryRoomLog(ctx context.Context, roomID, threadID, sender, query string, afterIngestSeq int64, limit int) ([]RoomLogEvent, error) {
	return s.SearchRoomLog(ctx, RoomLogQuery{RoomID: roomID, ThreadID: threadID, AllThreads: threadID == "", Sender: sender, Query: query, AfterSeq: afterIngestSeq, Limit: limit})
}

// SearchRoomLog returns newest first. By default an empty thread means the main timeline.
func (s *Store) SearchRoomLog(ctx context.Context, q RoomLogQuery) ([]RoomLogEvent, error) {
	stmt := "SELECT " + roomLogColumns + " FROM room_log WHERE room_id = ? AND ingest_seq > ? AND redacted = 0"
	args := []any{q.RoomID, q.AfterSeq}
	if !q.AllThreads {
		stmt += " AND thread_id = ?"
		args = append(args, q.ThreadID)
	}
	if q.BeforeSeq > 0 {
		stmt += " AND ingest_seq < ?"
		args = append(args, q.BeforeSeq)
	}
	if q.EventID != "" {
		stmt += " AND event_id = ?"
		args = append(args, q.EventID)
	}
	if q.Sender != "" {
		stmt += " AND sender_id = ?"
		args = append(args, q.Sender)
	}
	if q.Query != "" {
		term := strings.ToLower(q.Query)
		if strings.ToUpper(term) == term {
			// Uncased text (including Chinese) can stay entirely in SQLite.
			stmt += " AND instr(body, ?) > 0"
		} else {
			stmt += " AND ageage_contains(body, ?)"
		}
		args = append(args, term)
	}
	if q.Limit <= 0 {
		q.Limit = 100
	}
	rows, err := s.db.QueryContext(ctx, stmt+" ORDER BY ingest_seq DESC LIMIT ?", append(args, q.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]RoomLogEvent, 0)
	for rows.Next() {
		entry, err := scanRoomLog(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}

func (s *Store) ApplyEdit(ctx context.Context, roomID, targetEventID, senderID, newBody string) error {
	return applyEdit(ctx, s.db, roomID, targetEventID, senderID, newBody, "")
}

type roomLogExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func applyEdit(ctx context.Context, db roomLogExecer, roomID, targetEventID, senderID, newBody, newMeta string) error {
	return requireChanged(db.ExecContext(ctx, `UPDATE room_log SET body = ?, meta_json = COALESCE(NULLIF(?, ''), meta_json)
		WHERE room_id = ? AND event_id = ? AND sender_id = ? AND redacted = 0`,
		newBody, newMeta, roomID, targetEventID, senderID))
}

func (s *Store) ApplyRedaction(ctx context.Context, roomID, targetEventID string) error {
	return applyRedaction(ctx, s.db, roomID, targetEventID)
}

func applyRedaction(ctx context.Context, db roomLogExecer, roomID, targetEventID string) error {
	return requireChanged(db.ExecContext(ctx, "UPDATE room_log SET body = '', meta_json = '{}', redacted = 1 WHERE room_id = ? AND event_id = ?", roomID, targetEventID))
}

func (s *Store) GetRoomEvent(ctx context.Context, roomID, eventID string) (RoomLogEvent, bool, error) {
	v, err := scanRoomLog(s.db.QueryRowContext(ctx, "SELECT "+roomLogColumns+" FROM room_log WHERE room_id = ? AND event_id = ?", roomID, eventID))
	if errors.Is(err, sql.ErrNoRows) {
		return v, false, nil
	}
	return v, err == nil, err
}

func (s *Store) GetSyncState(ctx context.Context, accountKey string) (string, map[string]string, map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT room_id, since_token, prev_batch, room_meta_json FROM sync_state WHERE account_key = ?", accountKey)
	if err != nil {
		return "", nil, nil, err
	}
	defer rows.Close()
	var since string
	prevBatches, roomMeta := make(map[string]string), make(map[string]string)
	for rows.Next() {
		var room, token, prev, meta string
		if err := rows.Scan(&room, &token, &prev, &meta); err != nil {
			return "", nil, nil, err
		}
		if room == "" {
			since = token
		} else {
			prevBatches[room], roomMeta[room] = prev, meta
		}
	}
	return since, prevBatches, roomMeta, rows.Err()
}
