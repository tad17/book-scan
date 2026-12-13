package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "library dir with spaces")
	st, err := Open(filepath.Join(dir, "library.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestOpenCreatesSchema(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Books != 0 {
		t.Errorf("books = %d, want 0", stats.Books)
	}

	var mode string
	if err := st.DB().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
}

func TestFTS5(t *testing.T) {
	st := newTestStore(t)
	ok, err := st.HasFTS5(context.Background())
	if err != nil {
		t.Fatalf("HasFTS5: %v", err)
	}
	if !ok {
		t.Fatal("bundled SQLite has no FTS5")
	}

	if _, err := st.DB().Exec(`INSERT INTO books_fts (rowid, title, authors, annotation)
		VALUES (1, 'Война и мир', 'Толстой', 'роман-эпопея')`); err != nil {
		t.Fatalf("insert fts: %v", err)
	}

	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM books_fts WHERE books_fts MATCH 'толст*'`).Scan(&n); err != nil {
		t.Fatalf("match: %v", err)
	}
	if n != 1 {
		t.Errorf("matches = %d, want 1", n)
	}
}

func TestRoots(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	root, err := st.AddRoot(ctx, `E:\books`)
	if err != nil {
		t.Fatalf("AddRoot: %v", err)
	}
	if root.ID == 0 || !root.Enabled {
		t.Fatalf("unexpected root: %+v", root)
	}

	// Adding the same path twice must not create a duplicate.
	again, err := st.AddRoot(ctx, `E:\books`)
	if err != nil {
		t.Fatalf("AddRoot twice: %v", err)
	}
	if again.ID != root.ID {
		t.Errorf("id = %d, want %d", again.ID, root.ID)
	}

	roots, err := st.Roots(ctx)
	if err != nil {
		t.Fatalf("Roots: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("roots = %d, want 1", len(roots))
	}

	if err := st.RemoveRoot(ctx, root.ID); err != nil {
		t.Fatalf("RemoveRoot: %v", err)
	}
	if err := st.RemoveRoot(ctx, root.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("second RemoveRoot err = %v, want sql.ErrNoRows", err)
	}
}

func TestMigrationIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")

	for i := 0; i < 2; i++ {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		st.Close()
	}
}
