package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
)

// QuarantineCandidate is a book that can be moved to quarantine.
type QuarantineCandidate struct {
	ID       int64
	Title    string
	Authors  []string
	Hash     string
	Size     int64
	RootPath string
	RelPath  string
	AbsPath  string
	Status   int
	Missing  bool
	HasCover bool
}

// QuarantineCandidate loads one book with everything needed for a safe move.
func (s *Store) QuarantineCandidate(ctx context.Context, id int64) (QuarantineCandidate, error) {
	var b QuarantineCandidate
	var missing int
	var hasCover bool
	var root, rel string

	err := s.db.QueryRowContext(ctx, `
		SELECT b.id, b.title, coalesce(b.content_hash,''), b.size,
			r.path, b.rel_path, b.status, b.missing,
			b.cover_binary_id IS NOT NULL AND b.cover_binary_id <> '' AND b.cover_state <> 2
		FROM books b JOIN roots r ON r.id = b.root_id
		WHERE b.id = ?`, id).Scan(
		&b.ID, &b.Title, &b.Hash, &b.Size, &root, &rel, &b.Status, &missing, &hasCover,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	if err != nil {
		return b, err
	}

	b.Missing = missing != 0
	b.HasCover = hasCover
	b.RootPath = root
	b.RelPath = rel
	b.AbsPath = filepath.Join(root, filepath.FromSlash(rel))

	rows, err := s.db.QueryContext(ctx, `
		SELECT a.display_name FROM book_authors ba JOIN authors a ON a.id = ba.author_id
		WHERE ba.book_id = ? ORDER BY ba.ord`, id)
	if err != nil {
		return b, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return b, err
		}
		b.Authors = append(b.Authors, name)
	}
	return b, rows.Err()
}

// ActiveHashCopies returns books with the same content hash that are still in
// the library. excludeID skips the copy being moved; the caller must ensure
// the result is not empty, otherwise the last copy would be quarantined.
func (s *Store) ActiveHashCopies(ctx context.Context, hash string, excludeID int64) ([]QuarantineCandidate, error) {
	if strings.TrimSpace(hash) == "" {
		return nil, errors.New("store: empty hash")
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT b.id, b.title, coalesce(b.content_hash,''), b.size,
			r.path, b.rel_path, b.status, b.missing,
			b.cover_binary_id IS NOT NULL AND b.cover_binary_id <> '' AND b.cover_state <> 2
		FROM books b JOIN roots r ON r.id = b.root_id
		WHERE b.content_hash = ? AND b.status = 0 AND b.missing = 0 AND b.id <> ?
		ORDER BY length(b.rel_path), b.rel_path`, hash, excludeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []QuarantineCandidate{}
	for rows.Next() {
		var b QuarantineCandidate
		var missing int
		var root, rel string
		if err := rows.Scan(&b.ID, &b.Title, &b.Hash, &b.Size, &root, &rel,
			&b.Status, &missing, &b.HasCover); err != nil {
			return nil, err
		}
		b.Missing = missing != 0
		b.RootPath = root
		b.RelPath = rel
		b.AbsPath = filepath.Join(root, filepath.FromSlash(rel))
		out = append(out, b)
	}
	return out, rows.Err()
}

// QuarantineRecord is one journal entry.
type QuarantineRecord struct {
	ID             int64  `json:"id"`
	BatchID        string `json:"batchId"`
	BookID         int64  `json:"bookId"`
	Hash           string `json:"hash"`
	Size           int64  `json:"size"`
	OriginalPath   string `json:"originalPath"`
	QuarantinePath string `json:"quarantinePath"`
	State          string `json:"state"`
	CreatedAt      int64  `json:"createdAt"`
	RestoredAt     *int64 `json:"restoredAt,omitempty"`
	Title          string `json:"title,omitempty"`
}

// ErrAlreadyRestored is returned when a quarantine entry was restored twice.
var ErrAlreadyRestored = errors.New("store: quarantine entry is already restored")

// CommitQuarantine records a moved file and marks the book missing in one
// transaction. If it fails, the caller moves the file back.
func (s *Store) CommitQuarantine(ctx context.Context, rec QuarantineRecord) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO quarantine (batch_id, book_id, hash, size, original_path, quarantine_path)
		VALUES (?,?,?,?,?,?)`,
		rec.BatchID, rec.BookID, rec.Hash, rec.Size, rec.OriginalPath, rec.QuarantinePath)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}

	if err := setMissingTx(ctx, tx, rec.BookID, true); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// CommitRestore marks a journal entry restored and puts the book back into
// the library (missing = 0, FTS row restored).
func (s *Store) CommitRestore(ctx context.Context, entryID int64) (QuarantineRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return QuarantineRecord{}, err
	}
	defer tx.Rollback()

	var rec QuarantineRecord
	err = tx.QueryRowContext(ctx, `
		SELECT id, batch_id, book_id, hash, size, original_path, quarantine_path, state
		FROM quarantine WHERE id = ?`, entryID).
		Scan(&rec.ID, &rec.BatchID, &rec.BookID, &rec.Hash, &rec.Size,
			&rec.OriginalPath, &rec.QuarantinePath, &rec.State)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, ErrNotFound
	}
	if err != nil {
		return rec, err
	}
	if rec.State != "stored" {
		return rec, ErrAlreadyRestored
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE quarantine SET state = 'restored', restored_at = unixepoch() WHERE id = ?`, entryID); err != nil {
		return rec, err
	}
	if err := setMissingTx(ctx, tx, rec.BookID, false); err != nil {
		return rec, err
	}
	if err := tx.Commit(); err != nil {
		return rec, err
	}
	return rec, nil
}

// QuarantineEntry loads one journal entry.
func (s *Store) QuarantineEntry(ctx context.Context, id int64) (QuarantineRecord, error) {
	var rec QuarantineRecord
	var restored sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT q.id, q.batch_id, q.book_id, q.hash, q.size, q.original_path,
			q.quarantine_path, q.state, q.created_at, q.restored_at, coalesce(b.title,'')
		FROM quarantine q LEFT JOIN books b ON b.id = q.book_id
		WHERE q.id = ?`, id).
		Scan(&rec.ID, &rec.BatchID, &rec.BookID, &rec.Hash, &rec.Size,
			&rec.OriginalPath, &rec.QuarantinePath, &rec.State, &rec.CreatedAt, &restored, &rec.Title)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, ErrNotFound
	}
	if err != nil {
		return rec, err
	}
	if restored.Valid {
		rec.RestoredAt = &restored.Int64
	}
	return rec, nil
}

// QuarantineBatch groups journal entries by the operation that created them.
type QuarantineBatch struct {
	BatchID    string             `json:"batchId"`
	CreatedAt  int64              `json:"createdAt"`
	Stored     int                `json:"stored"`
	Count      int                `json:"count"`
	Size       int64              `json:"size"`       // all entries of the batch
	StoredSize int64              `json:"storedSize"` // entries still in quarantine
	Entries    []QuarantineRecord `json:"entries"`
}

// QuarantineList returns recent batches, newest first.
func (s *Store) QuarantineList(ctx context.Context, limit int) ([]QuarantineBatch, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT q.id, q.batch_id, q.book_id, q.hash, q.size, q.original_path,
			q.quarantine_path, q.state, q.created_at, q.restored_at, coalesce(b.title,'')
		FROM quarantine q LEFT JOIN books b ON b.id = q.book_id
		ORDER BY q.id DESC
		LIMIT ?`, limit*50)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	batches := []QuarantineBatch{}
	index := map[string]int{}
	for rows.Next() {
		var rec QuarantineRecord
		var restored sql.NullInt64
		if err := rows.Scan(&rec.ID, &rec.BatchID, &rec.BookID, &rec.Hash, &rec.Size,
			&rec.OriginalPath, &rec.QuarantinePath, &rec.State, &rec.CreatedAt, &restored, &rec.Title); err != nil {
			return nil, err
		}
		if restored.Valid {
			rec.RestoredAt = &restored.Int64
		}

		i, ok := index[rec.BatchID]
		if !ok {
			if len(batches) >= limit {
				continue
			}
			batches = append(batches, QuarantineBatch{BatchID: rec.BatchID, CreatedAt: rec.CreatedAt})
			i = len(batches) - 1
			index[rec.BatchID] = i
		}
		b := &batches[i]
		b.Entries = append(b.Entries, rec)
		b.Count++
		b.Size += rec.Size
		if rec.State == "stored" {
			b.Stored++
			b.StoredSize += rec.Size
		}
	}
	return batches, rows.Err()
}

// RestoreByBatch returns stored entries of a batch.
func (s *Store) RestoreByBatch(ctx context.Context, batchID string) ([]QuarantineRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, batch_id, book_id, hash, size, original_path, quarantine_path, state
		FROM quarantine WHERE batch_id = ? AND state = 'stored' ORDER BY id`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []QuarantineRecord{}
	for rows.Next() {
		var rec QuarantineRecord
		if err := rows.Scan(&rec.ID, &rec.BatchID, &rec.BookID, &rec.Hash, &rec.Size,
			&rec.OriginalPath, &rec.QuarantinePath, &rec.State); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// setMissingTx flips the missing flag and keeps FTS in sync inside a tx.
func setMissingTx(ctx context.Context, tx *sql.Tx, bookID int64, missing bool) error {
	if err := exec(ctx, tx, `UPDATE books SET missing = ? WHERE id = ?`, boolInt(missing), bookID); err != nil {
		return err
	}
	if missing {
		return exec(ctx, tx, `DELETE FROM books_fts WHERE rowid = ?`, bookID)
	}

	var title, annotation string
	if err := tx.QueryRowContext(ctx,
		`SELECT title, coalesce(annotation_text,'') FROM books WHERE id = ?`, bookID).
		Scan(&title, &annotation); err != nil {
		return err
	}

	var authors string
	rows, err := tx.QueryContext(ctx, `
		SELECT a.display_name FROM book_authors ba JOIN authors a ON a.id = ba.author_id
		WHERE ba.book_id = ? ORDER BY ba.ord`, bookID)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	rows.Close()
	authors = strings.Join(names, ", ")

	if err := exec(ctx, tx, `DELETE FROM books_fts WHERE rowid = ?`, bookID); err != nil {
		return err
	}
	return exec(ctx, tx, `INSERT INTO books_fts (rowid, title, authors, annotation) VALUES (?,?,?,?)`,
		bookID, title, authors, annotation)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func exec(ctx context.Context, db execer, query string, args ...any) error {
	_, err := db.ExecContext(ctx, query, args...)
	return err
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
