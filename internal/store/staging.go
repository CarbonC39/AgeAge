package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

const tempGracePeriod = time.Hour

var ErrStagedTooLarge = errors.New("staged file exceeds the size limit")
var ErrStagedQuota = errors.New("staging quota cannot accommodate the file")

// SetStagedMaxBytes sets the total byte quota for publication. A negative
// limit disables quota-based eviction on publication.
func (s *Store) SetStagedMaxBytes(limit int64) {
	s.stagedMaxBytes.Store(limit)
}

type StagedFile struct {
	Ref, Path, SessionID, Kind, State, MIME, Filename string
	Bytes, CreatedAt, LastAccessedAt                  int64
}

const stagedColumns = "ref, path, session_id, kind, state, mime, filename, bytes, created_at, last_accessed_at"

func scanStaged(row scanner) (StagedFile, error) {
	var v StagedFile
	err := row.Scan(&v.Ref, &v.Path, &v.SessionID, &v.Kind, &v.State, &v.MIME, &v.Filename, &v.Bytes, &v.CreatedAt, &v.LastAccessedAt)
	return v, err
}

// Pin protects a ref from disk removal until the matching Unpin.
func (s *Store) Pin(ref string) {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	s.pins[ref]++
}

func (s *Store) Unpin(ref string) {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	if s.pins[ref] <= 1 {
		delete(s.pins, ref)
		return
	}
	s.pins[ref]--
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (s *Store) StageStream(ctx context.Context, sessionID, kind, filename, mime string, r io.Reader, maxBytes int64) (StagedFile, error) {
	return s.stageStream(ctx, sessionID, kind, filename, mime, r, maxBytes, false)
}

func (s *Store) StagePinned(ctx context.Context, sessionID, kind, filename, mime string, r io.Reader, maxBytes int64) (StagedFile, error) {
	return s.stageStream(ctx, sessionID, kind, filename, mime, r, maxBytes, true)
}

func (s *Store) stageStream(ctx context.Context, sessionID, kind, filename, mime string, r io.Reader, maxBytes int64, pin bool) (StagedFile, error) {
	if kind != "upload" && kind != "tool_output" {
		return StagedFile{}, fmt.Errorf("invalid staged file kind %q", kind)
	}
	if maxBytes < 0 {
		return StagedFile{}, errors.New("staged size limit must be nonnegative")
	}
	if err := ctx.Err(); err != nil {
		return StagedFile{}, err
	}
	s.pinMu.Lock()
	temp, err := os.CreateTemp(filepath.Join(s.stagedDir, ".tmp"), "stage-")
	if err == nil {
		s.streams[temp.Name()] = struct{}{}
	}
	s.pinMu.Unlock()
	if err != nil {
		return StagedFile{}, err
	}
	defer func() {
		s.pinMu.Lock()
		defer s.pinMu.Unlock()
		os.Remove(temp.Name())
		delete(s.streams, temp.Name())
	}()

	var reader io.Reader = contextReader{ctx, r}
	if maxBytes < math.MaxInt64 {
		reader = io.LimitReader(reader, maxBytes+1)
	}
	size, err := io.Copy(temp, reader)
	if err == nil && size > maxBytes {
		err = ErrStagedTooLarge
	}
	if err == nil {
		err = temp.Sync()
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return StagedFile{}, err
	}

	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	var exists bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id = ?)", sessionID).Scan(&exists); err != nil {
		return StagedFile{}, err
	}
	if !exists {
		return StagedFile{}, ErrNotFound
	}
	if err := s.reserveStagedBytes(ctx, size); err != nil {
		return StagedFile{}, err
	}
	ref := "att-" + uuid.NewString()
	path := filepath.Join(s.stagedDir, ref)
	ts := now()
	file := StagedFile{Ref: ref, Path: path, SessionID: sessionID, Kind: kind, State: "pending",
		MIME: defaultString(mime, "application/octet-stream"), Filename: filename, Bytes: size,
		CreatedAt: ts, LastAccessedAt: ts}
	if err := requireChanged(s.db.ExecContext(ctx, `INSERT INTO staged_files (`+stagedColumns+`)
		SELECT ?, ?, id, ?, ?, ?, ?, ?, ?, ? FROM sessions WHERE id = ?`,
		file.Ref, file.Path, file.Kind, file.State, file.MIME, file.Filename, file.Bytes, ts, ts, sessionID)); err != nil {
		return StagedFile{}, err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return StagedFile{}, errors.Join(err, s.abandonStage(ref))
	}
	if err := syncDirectory(s.stagedDir); err != nil {
		return StagedFile{}, errors.Join(err, s.abandonStage(ref))
	}
	if err := requireChanged(s.db.ExecContext(ctx, "UPDATE staged_files SET state = 'ready' WHERE ref = ?", ref)); err != nil {
		return StagedFile{}, errors.Join(err, s.abandonStage(ref))
	}
	file.State = "ready"
	if pin {
		s.pins[ref]++
	}
	return file, nil
}

func (s *Store) abandonStage(ref string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.db.ExecContext(ctx, "UPDATE staged_files SET state = 'deleting' WHERE ref = ? AND state = 'pending'", ref)
	return err
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (s *Store) OpenStaged(ctx context.Context, sessionID, ref string) (*os.File, StagedFile, error) {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	meta, err := scanStaged(s.db.QueryRowContext(ctx, "SELECT "+stagedColumns+
		" FROM staged_files WHERE session_id = ? AND ref = ? AND state = 'ready'", sessionID, ref))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return nil, StagedFile{}, err
	}
	path, err := s.stagedPath(meta)
	if err != nil {
		return nil, StagedFile{}, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, StagedFile{}, err
	}
	if !info.Mode().IsRegular() {
		return nil, StagedFile{}, fmt.Errorf("staged file %q is not a regular file", ref)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, StagedFile{}, err
	}
	meta.LastAccessedAt = now()
	if _, err := s.db.ExecContext(ctx, "UPDATE staged_files SET last_accessed_at = ? WHERE ref = ?", meta.LastAccessedAt, ref); err != nil {
		return nil, StagedFile{}, errors.Join(err, file.Close())
	}
	return file, meta, nil
}

func (s *Store) stagedPath(file StagedFile) (string, error) {
	path := filepath.Join(s.stagedDir, file.Ref)
	if !validFileName(file.Ref) || path != file.Path {
		return "", fmt.Errorf("invalid path for staged file %q", file.Ref)
	}
	return path, nil
}

func (s *Store) LinkMessageFiles(ctx context.Context, messageID int64, refs []string) error {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		return linkMessageFiles(ctx, tx, messageID, refs)
	})
}

func linkMessageFiles(ctx context.Context, tx *sql.Tx, messageID int64, refs []string) error {
	for _, ref := range refs {
		var valid bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN staged_files s
			ON m.session_id = s.session_id WHERE m.id = ? AND s.ref = ? AND s.state = 'ready')`, messageID, ref).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("ready staged file %q for message %d: %w", ref, messageID, ErrNotFound)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO message_files (message_id, ref) VALUES (?, ?)
			ON CONFLICT(message_id, ref) DO NOTHING`, messageID, ref); err != nil {
			return err
		}
	}
	return nil
}

type GCStats struct {
	FilesRemoved                                                      int   `json:"files_removed"`
	BytesRemoved                                                      int64 `json:"bytes_removed"`
	TempRemoved                                                       int   `json:"temp_removed"`
	OrphansRemoved                                                    int   `json:"orphans_removed"`
	RecoveredPending, RecoveredDeleting, SkippedActive, RoomLogPruned int
	StagedBytesAfter                                                  int64
}

// GC applies the byte and age limits. A negative byte limit or nonpositive
// age disables that individual limit.
func (s *Store) GC(ctx context.Context, maxBytes int64, ttlDays int) (GCStats, error) {
	return s.RunGC(ctx, GCOptions{MaxBytes: maxBytes, MaxAge: time.Duration(ttlDays) * 24 * time.Hour, ForceExpiredUploads: true})
}

type GCOptions struct {
	MaxBytes                    int64
	MaxAge                      time.Duration
	DryRun, ForceExpiredUploads bool
	RoomLogLimit                int
}

func (s *Store) StagedUsage(ctx context.Context) (count int, size int64, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM staged_files WHERE state='ready'").Scan(&count, &size)
	return
}

func (s *Store) RunGC(ctx context.Context, opts GCOptions) (GCStats, error) {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	var stats GCStats
	if err := s.sweep(ctx, &stats, opts.DryRun); err != nil {
		return stats, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+stagedColumns+" FROM staged_files WHERE ref NOT IN (SELECT ref FROM message_files) ORDER BY kind,last_accessed_at,ref")
	candidates, err := collect(rows, err, scanStaged)
	if err != nil {
		return stats, err
	}
	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(bytes),0) FROM staged_files").Scan(&total); err != nil {
		return stats, err
	}
	var collectFiles, excess []StagedFile
	cutoff := time.Now().Add(-opts.MaxAge).UnixMilli()
	for _, file := range candidates {
		if s.pins[file.Ref] > 0 {
			stats.SkippedActive++
			continue
		}
		expired := opts.MaxAge > 0 && file.LastAccessedAt < cutoff && (file.Kind != "upload" || opts.ForceExpiredUploads)
		if file.State != "ready" || expired {
			collectFiles = append(collectFiles, file)
			total -= file.Bytes
			continue
		}
		excess = append(excess, file)
	}
	for _, file := range excess {
		if opts.MaxBytes < 0 || total <= opts.MaxBytes {
			break
		}
		collectFiles = append(collectFiles, file)
		total -= file.Bytes
	}
	for _, file := range collectFiles {
		switch file.State {
		case "pending":
			stats.RecoveredPending++
		case "deleting":
			stats.RecoveredDeleting++
		}
		if opts.DryRun {
			stats.FilesRemoved++
			stats.BytesRemoved += file.Bytes
		}
	}
	if !opts.DryRun {
		if err := s.transaction(ctx, func(tx *sql.Tx) error {
			for _, file := range collectFiles {
				if _, err := tx.ExecContext(ctx, "UPDATE staged_files SET state='deleting' WHERE ref=?", file.Ref); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return stats, err
		}
		if err := s.unlinkDeleting(ctx, &stats); err != nil {
			return stats, err
		}
	}
	stats.StagedBytesAfter = total
	if opts.RoomLogLimit > 0 {
		const old = "SELECT ingest_seq FROM (SELECT ingest_seq, ROW_NUMBER() OVER (PARTITION BY room_id ORDER BY ingest_seq DESC) AS n FROM room_log) WHERE n > ?"
		if opts.DryRun {
			err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+old+")", opts.RoomLogLimit).Scan(&stats.RoomLogPruned)
		} else {
			var result sql.Result
			result, err = s.db.ExecContext(ctx, "DELETE FROM room_log WHERE ingest_seq IN ("+old+")", opts.RoomLogLimit)
			if err == nil {
				count, countErr := result.RowsAffected()
				stats.RoomLogPruned = int(count)
				err = countErr
			}
		}
	}
	if !opts.DryRun && err == nil {
		_, err = s.db.ExecContext(ctx, "PRAGMA incremental_vacuum")
	}
	return stats, err
}

func (s *Store) reapUnready(ctx context.Context, stats *GCStats) error {
	if _, err := s.db.ExecContext(ctx, "UPDATE staged_files SET state = 'deleting' WHERE state = 'pending'"); err != nil {
		return err
	}
	return s.unlinkDeleting(ctx, stats)
}

func (s *Store) reserveStagedBytes(ctx context.Context, size int64) error {
	quota := s.stagedMaxBytes.Load()
	if quota < 0 {
		return nil
	}
	if size > quota {
		return ErrStagedQuota
	}
	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(bytes), 0) FROM staged_files").Scan(&total); err != nil {
		return err
	}
	if total <= quota-size {
		return nil
	}
	stats := GCStats{}
	if err := s.reapUnready(ctx, &stats); err != nil {
		return err
	}
	if err := s.markForGC(ctx, quota-size, 0, true); err != nil {
		return err
	}
	return s.unlinkDeleting(ctx, &stats)
}

func (s *Store) markForGC(ctx context.Context, maxBytes int64, ttlDays int, requireSpace bool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var total int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(bytes), 0) FROM staged_files").Scan(&total); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+stagedColumns+` FROM staged_files
			WHERE state = 'ready' AND ref NOT IN (SELECT ref FROM message_files)
			ORDER BY kind, last_accessed_at, ref`)
		candidates, err := collect(rows, err, scanStaged)
		if err != nil {
			return err
		}
		cutoff := time.Now().AddDate(0, 0, -ttlDays).UnixMilli()
		expired, excess := make([]StagedFile, 0), make([]StagedFile, 0)
		for _, candidate := range candidates {
			if s.pins[candidate.Ref] > 0 {
				continue
			}
			if ttlDays > 0 && candidate.LastAccessedAt < cutoff {
				expired = append(expired, candidate)
				total -= candidate.Bytes
			} else {
				excess = append(excess, candidate)
			}
		}
		for _, candidate := range excess {
			if maxBytes < 0 || total <= maxBytes {
				break
			}
			expired = append(expired, candidate)
			total -= candidate.Bytes
		}
		if requireSpace && total > maxBytes {
			return ErrStagedQuota
		}
		for _, candidate := range expired {
			if _, err := tx.ExecContext(ctx, "UPDATE staged_files SET state = 'deleting' WHERE ref = ?", candidate.Ref); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) unlinkDeleting(ctx context.Context, stats *GCStats) error {
	rows, err := s.db.QueryContext(ctx, "SELECT "+stagedColumns+` FROM staged_files
		WHERE state = 'deleting' AND ref NOT IN (SELECT ref FROM message_files)`)
	files, err := collect(rows, err, scanStaged)
	if err != nil {
		return err
	}
	var failures error
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		if s.pins[file.Ref] > 0 {
			continue
		}
		path, err := s.stagedPath(file)
		if err == nil {
			err = os.Remove(path)
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		}
		if err == nil {
			err = syncDirectory(s.stagedDir)
		}
		if err == nil {
			_, err = s.db.ExecContext(ctx, "DELETE FROM staged_files WHERE ref = ? AND state = 'deleting'", file.Ref)
		}
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		stats.FilesRemoved++
		stats.BytesRemoved += file.Bytes
	}
	return failures
}

func (s *Store) sweep(ctx context.Context, stats *GCStats, dryRun bool) error {
	tmpDir := filepath.Join(s.stagedDir, ".tmp")
	tempEntries, err := os.ReadDir(tmpDir)
	if err != nil && !(dryRun && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	cutoff := time.Now().Add(-tempGracePeriod)
	for _, entry := range tempEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(tmpDir, entry.Name())
		if _, active := s.streams[path]; active || entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(cutoff) {
			if !dryRun {
				if err := os.Remove(path); err != nil {
					return err
				}
			}
			stats.TempRemoved++
		}
	}
	entries, err := os.ReadDir(s.stagedDir)
	if err != nil && !(dryRun && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT ref FROM staged_files")
	refs, err := collect(rows, err, func(row scanner) (string, error) {
		var ref string
		err := row.Scan(&ref)
		return ref, err
	})
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(refs))
	for _, ref := range refs {
		known[ref] = true
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || known[entry.Name()] || s.pins[entry.Name()] > 0 {
			continue
		}
		if !dryRun {
			if err := os.Remove(filepath.Join(s.stagedDir, entry.Name())); err != nil {
				return err
			}
		}
		stats.OrphansRemoved++
	}
	return nil
}
