package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Counts are the progress numbers of a scan.
type Counts struct {
	Seen    int64 `json:"seen"`
	New     int64 `json:"new"`
	Updated int64 `json:"updated"`
	Skipped int64 `json:"skipped"`
	Failed  int64 `json:"failed"`
	Missing int64 `json:"missing"`
}

// ScanRow is a scan history entry.
type ScanRow struct {
	ID         int64  `json:"id"`
	RootID     *int64 `json:"rootId,omitempty"`
	RootPath   string `json:"root,omitempty"`
	Mode       string `json:"mode"`
	State      string `json:"state"`
	StartedAt  int64  `json:"startedAt"`
	FinishedAt *int64 `json:"finishedAt,omitempty"`
	Counts
	Message string `json:"message,omitempty"`
}

// MarkStaleScans finishes scans whose heartbeat is older than age. A live CLI
// scan updates its heartbeat every second, so it is never touched.
func (s *Store) MarkStaleScans(ctx context.Context, age time.Duration) (int64, error) {
	cutoff := time.Now().Add(-age).Unix()
	res, err := s.db.ExecContext(ctx, `
		UPDATE scans
		SET state = 'canceled', finished_at = unixepoch(),
			message = trim(coalesce(message, '') || ' (прервано)')
		WHERE state = 'running' AND coalesce(heartbeat_at, started_at) < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CreateScan inserts a running scan and returns its id.
func (s *Store) CreateScan(ctx context.Context, rootID int64, mode string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO scans (root_id, mode, state, heartbeat_at)
		VALUES (NULLIF(?, 0), ?, 'running', unixepoch())
		RETURNING id`, rootID, mode).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// UpdateScan persists live counters (called periodically, not per file).
func (s *Store) UpdateScan(ctx context.Context, id int64, c Counts, message string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE scans SET files_seen = ?, files_new = ?, files_updated = ?,
			files_skipped = ?, files_failed = ?, message = ?, heartbeat_at = unixepoch()
		WHERE id = ?`,
		c.Seen, c.New, c.Updated, c.Skipped, c.Failed, message, id)
	return err
}

// FinishScan writes the final state and counters.
func (s *Store) FinishScan(ctx context.Context, id int64, state string, c Counts, message string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE scans SET state = ?, finished_at = unixepoch(), heartbeat_at = unixepoch(),
			files_seen = ?, files_new = ?, files_updated = ?,
			files_skipped = ?, files_failed = ?, message = ?
		WHERE id = ?`,
		state, c.Seen, c.New, c.Updated, c.Skipped, c.Failed, message, id)
	return err
}

// Scan returns one scan row.
func (s *Store) Scan(ctx context.Context, id int64) (ScanRow, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT s.id, s.root_id, r.path, s.mode, s.state, s.started_at, s.finished_at,
			s.files_seen, s.files_new, s.files_updated, s.files_skipped, s.files_failed,
			coalesce(s.message, '')
		FROM scans s LEFT JOIN roots r ON r.id = s.root_id
		WHERE s.id = ?`, id)
	return scanRow(row)
}

// Scans lists recent scans, newest first.
func (s *Store) Scans(ctx context.Context, limit int) ([]ScanRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.root_id, r.path, s.mode, s.state, s.started_at, s.finished_at,
			s.files_seen, s.files_new, s.files_updated, s.files_skipped, s.files_failed,
			coalesce(s.message, '')
		FROM scans s LEFT JOIN roots r ON r.id = s.root_id
		ORDER BY s.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ScanRow{}
	for rows.Next() {
		row, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRow(row rowScanner) (ScanRow, error) {
	var r ScanRow
	var rootID sql.NullInt64
	var finished sql.NullInt64
	var rootPath sql.NullString
	err := row.Scan(&r.ID, &rootID, &rootPath, &r.Mode, &r.State, &r.StartedAt, &finished,
		&r.Seen, &r.New, &r.Updated, &r.Skipped, &r.Failed, &r.Message)
	if errors.Is(err, sql.ErrNoRows) {
		return ScanRow{}, ErrNotFound
	}
	if err != nil {
		return ScanRow{}, err
	}
	if rootID.Valid {
		r.RootID = &rootID.Int64
	}
	r.RootPath = rootPath.String
	if finished.Valid {
		r.FinishedAt = &finished.Int64
	}
	return r, nil
}

// Issue is a file that could not be parsed.
type Issue struct {
	ID        int64  `json:"id"`
	ScanID    int64  `json:"scanId"`
	RelPath   string `json:"relPath"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"createdAt"`
}

// Issues lists the most recent parse problems, newest first.
func (s *Store) Issues(ctx context.Context, limit int) ([]Issue, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, coalesce(scan_id, 0), rel_path, kind, coalesce(message, ''), created_at
		FROM scan_issues ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Issue{}
	for rows.Next() {
		var it Issue
		if err := rows.Scan(&it.ID, &it.ScanID, &it.RelPath, &it.Kind, &it.Message, &it.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
