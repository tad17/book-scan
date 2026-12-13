package scan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tad17/book-scan/internal/store"
)

func fb2File(title, author, genre, series string) string {
	seq := ""
	if series != "" {
		seq = `<sequence name="` + series + `" number="2"/>`
	}
	return `<?xml version="1.0" encoding="utf-8"?>
<FictionBook xmlns="http://www.gribuser.ru/xml/fictionbook/2.0" xmlns:l="http://www.w3.org/1999/xlink">
  <description>
    <title-info>
      <genre>` + genre + `</genre>
      <author><first-name>` + author + `</first-name></author>
      <book-title>` + title + `</book-title>
      <annotation><p>Аннотация <emphasis>книги</emphasis>.</p></annotation>
      <lang>ru</lang>
      ` + seq + `
    </title-info>
  </description>
  <body><section><p>` + strings.Repeat("тело книги ", 2000) + `</p></section></body>
</FictionBook>`
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func runScan(t *testing.T, r *Runner, req Request) Progress {
	t.Helper()

	job, err := r.Start(req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-job.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("scan did not finish in 30s")
	}
	return job.Snapshot()
}

func TestScanPipeline(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	dir := t.TempDir()
	writeFile(t, dir, "a.fb2", fb2File("Война и мир", "Лев Толстой", "prose_classic", "Война и мир"))
	writeFile(t, dir, "sub/b.fb2", fb2File("Анна Каренина", "Лев Толстой", "prose_classic", ""))
	writeFile(t, dir, "broken.fb2", "not xml at all")
	writeFile(t, dir, "ignore.txt", "not a book")

	root, err := st.AddRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}

	runner := New(st, Config{Workers: 2, Batch: 2})
	p := runScan(t, runner, Request{RootID: root.ID})

	if p.State != "done" {
		t.Fatalf("state = %q, error = %q", p.State, p.Error)
	}
	if p.Seen != 3 || p.New != 2 || p.Failed != 1 {
		t.Errorf("progress = %+v", p)
	}

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Books != 2 || stats.Authors != 1 || stats.Series != 1 {
		t.Errorf("stats = %+v", stats)
	}
	if stats.Issues != 1 {
		t.Errorf("issues = %d, want 1", stats.Issues)
	}

	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM books_fts WHERE books_fts MATCH 'толст*'`).Scan(&n); err != nil {
		t.Fatalf("fts: %v", err)
	}
	if n != 2 {
		t.Errorf("fts matches = %d, want 2", n)
	}
	if err := st.DB().QueryRow(`SELECT count(*) FROM books_fts WHERE books_fts MATCH 'анна'`).Scan(&n); err != nil {
		t.Fatalf("fts: %v", err)
	}
	if n != 1 {
		t.Errorf("fts title matches = %d, want 1", n)
	}

	// Second pass: everything unchanged, nothing re-parsed.
	p = runScan(t, runner, Request{RootID: root.ID})
	if p.State != "done" {
		t.Fatalf("second scan state = %q (%s)", p.State, p.Error)
	}
	if p.Skipped != 3 || p.New != 0 || p.Updated != 0 || p.Failed != 0 {
		t.Errorf("second pass progress = %+v", p)
	}

	// Touch one file: it must be re-parsed, the others skipped.
	bPath := filepath.Join(dir, "sub/b.fb2")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(bPath, future, future); err != nil {
		t.Fatal(err)
	}

	p = runScan(t, runner, Request{RootID: root.ID})
	if p.Updated != 1 || p.Skipped != 2 {
		t.Errorf("touch pass progress = %+v", p)
	}

	// Remove a file: it becomes missing, not deleted.
	if err := os.Remove(filepath.Join(dir, "a.fb2")); err != nil {
		t.Fatal(err)
	}
	p = runScan(t, runner, Request{RootID: root.ID})
	if p.Missing != 1 {
		t.Errorf("missing = %d, want 1", p.Missing)
	}
	if err := st.DB().QueryRow(`SELECT count(*) FROM books WHERE missing = 1`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("missing rows = %d, want 1", n)
	}
	if err := st.DB().QueryRow(`SELECT count(*) FROM books_fts WHERE books_fts MATCH 'война'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("missing book is still searchable (%d)", n)
	}

	// Full scan re-parses what is left.
	p = runScan(t, runner, Request{RootID: root.ID, Full: true})
	if p.Updated != 1 || p.Failed != 1 || p.Skipped != 0 {
		t.Errorf("full pass progress = %+v", p)
	}
}

func TestScanNoRoots(t *testing.T) {
	st := newStore(t)
	runner := New(st, Config{Workers: 1, Batch: 10})

	if _, err := runner.Start(Request{}); err == nil {
		t.Fatal("expected ErrNoRoots")
	}
}

func TestScanBusy(t *testing.T) {
	st := newStore(t)
	runner := New(st, Config{Workers: 1, Batch: 10})

	// Simulate a running job without touching the DB.
	runner.active = &Job{done: make(chan struct{})}
	t.Cleanup(func() { close(runner.active.done) })

	if _, err := runner.Start(Request{}); err == nil {
		t.Fatal("expected ErrBusy")
	}
}
