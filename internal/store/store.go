// Package store owns the SQLite database: connection setup, migrations and
// queries. It knows nothing about scanning or HTTP.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = sql.ErrNoRows

// Store is a thin wrapper around *sql.DB.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens (and creates if needed) the database at path, applies pending
// migrations and returns the store.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("store: create dir: %w", err)
	}

	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}

	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping %s: %w", path, err)
	}

	s := &Store{db: db, path: path}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the underlying handle for packages that need a transaction.
func (s *Store) DB() *sql.DB { return s.db }

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

func dsn(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}

	u := &url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(abs)}
	q := u.Query()
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(1)")
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("store: read user_version: %w", err)
	}

	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return fmt.Errorf("store: list migrations: %w", err)
	}
	sort.Strings(files)

	for _, file := range files {
		n, err := migrationNumber(file)
		if err != nil {
			return err
		}
		if n <= version {
			continue
		}

		body, err := migrations.ReadFile(file)
		if err != nil {
			return fmt.Errorf("store: read %s: %w", file, err)
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: begin migration %s: %w", file, err)
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: apply %s: %w", file, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", n)); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: set user_version %d: %w", n, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit %s: %w", file, err)
		}
	}
	return nil
}

func migrationNumber(path string) (int, error) {
	base := filepath.Base(path)
	prefix, _, ok := strings.Cut(base, "_")
	if !ok {
		return 0, fmt.Errorf("store: migration %q has no numeric prefix", base)
	}
	n, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, fmt.Errorf("store: migration %q: bad prefix: %w", base, err)
	}
	return n, nil
}

// CompileOptions returns the SQLite compile-time options (used by `doctor` to
// verify FTS5 support).
func (s *Store) CompileOptions(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA compile_options")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var opt string
		if err := rows.Scan(&opt); err != nil {
			return nil, err
		}
		out = append(out, opt)
	}
	return out, rows.Err()
}

// HasFTS5 reports whether the bundled SQLite has FTS5.
func (s *Store) HasFTS5(ctx context.Context) (bool, error) {
	opts, err := s.CompileOptions(ctx)
	if err != nil {
		return false, err
	}
	for _, opt := range opts {
		if opt == "ENABLE_FTS5" {
			return true, nil
		}
	}
	return false, nil
}

// Root is a library directory.
type Root struct {
	ID      int64  `json:"id"`
	Path    string `json:"path"`
	Enabled bool   `json:"enabled"`
}

// Roots lists configured library directories.
func (s *Store) Roots(ctx context.Context) ([]Root, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, path, enabled FROM roots ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Root{}
	for rows.Next() {
		var r Root
		var enabled int
		if err := rows.Scan(&r.ID, &r.Path, &enabled); err != nil {
			return nil, err
		}
		r.Enabled = enabled != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// Root returns one library directory.
func (s *Store) Root(ctx context.Context, id int64) (Root, error) {
	var r Root
	var enabled int
	err := s.db.QueryRowContext(ctx, `SELECT id, path, enabled FROM roots WHERE id = ?`, id).
		Scan(&r.ID, &r.Path, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return Root{}, ErrNotFound
	}
	if err != nil {
		return Root{}, err
	}
	r.Enabled = enabled != 0
	return r, nil
}

// AddRoot inserts (or re-enables) a library directory.
func (s *Store) AddRoot(ctx context.Context, path string) (Root, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || path == "." {
		return Root{}, errors.New("store: empty root path")
	}

	var r Root
	var enabled int
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO roots (path, enabled) VALUES (?, 1)
		ON CONFLICT(path) DO UPDATE SET enabled = 1
		RETURNING id, path, enabled`, path).Scan(&r.ID, &r.Path, &enabled)
	if err != nil {
		return Root{}, fmt.Errorf("store: add root: %w", err)
	}
	r.Enabled = enabled != 0
	return r, nil
}

// RemoveRoot deletes a root and, by cascade, its books.
func (s *Store) RemoveRoot(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM roots WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Analyze refreshes SQLite statistics. The catalog planner needs them: on a
// fresh 100k database it otherwise picks full table scans.
func (s *Store) Analyze(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `ANALYZE`)
	return err
}

// Stats is the dashboard summary.
type Stats struct {
	Books      int64 `json:"books"`
	Authors    int64 `json:"authors"`
	Series     int64 `json:"series"`
	Genres     int64 `json:"genres"`
	WithCovers int64 `json:"withCovers"`
	Issues     int64 `json:"issues"`
	TotalBytes int64 `json:"totalBytes"`
	Languages  int64 `json:"languages"`
	LastScanAt int64 `json:"lastScanAt"`
}

// Stats returns cheap aggregate counters.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	row := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT count(*) FROM books WHERE status = 0),
			(SELECT count(*) FROM authors),
			(SELECT count(*) FROM series),
			(SELECT count(*) FROM genres),
			(SELECT count(*) FROM books WHERE cover_binary_id IS NOT NULL AND cover_binary_id <> '' AND cover_state <> 2),
			(SELECT count(*) FROM scan_issues),
			(SELECT coalesce(sum(size), 0) FROM books WHERE status = 0),
			(SELECT count(DISTINCT lang) FROM books WHERE status = 0 AND lang IS NOT NULL AND lang <> ''),
			(SELECT coalesce(max(finished_at), 0) FROM scans WHERE state = 'done')`)
	if err := row.Scan(&st.Books, &st.Authors, &st.Series, &st.Genres,
		&st.WithCovers, &st.Issues, &st.TotalBytes, &st.Languages, &st.LastScanAt); err != nil {
		return Stats{}, fmt.Errorf("store: stats: %w", err)
	}
	return st, nil
}
