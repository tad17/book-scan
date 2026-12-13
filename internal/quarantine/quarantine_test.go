package quarantine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/tad17/book-scan/internal/store"
)

const bookXML = `<FictionBook><description><title-info><book-title>Дубль</book-title></title-info></description></FictionBook>`

func setup(t *testing.T) (*store.Store, *Service, string, string, int64, int64) {
	t.Helper()

	dir := t.TempDir()
	a := filepath.Join(dir, "a.fb2")
	b := filepath.Join(dir, "b.fb2")
	if err := os.WriteFile(a, []byte(bookXML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte(bookXML), 0o644); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256([]byte(bookXML))
	hash := hex.EncodeToString(sum[:])

	st, err := store.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	ctx := context.Background()
	root, err := st.AddRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteBooks(ctx, []store.BookRecord{
		{RootID: root.ID, RelPath: "a.fb2", Size: int64(len(bookXML)), MTime: 1, ScanID: 1,
			Title: "Копия А", Hash: hash, Status: 0},
		{RootID: root.ID, RelPath: "b.fb2", Size: int64(len(bookXML)), MTime: 2, ScanID: 1,
			Title: "Копия Б", Hash: hash, Status: 0},
	}); err != nil {
		t.Fatal(err)
	}

	var idA, idB int64
	if err := st.DB().QueryRow(`SELECT id FROM books WHERE rel_path = 'a.fb2'`).Scan(&idA); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().QueryRow(`SELECT id FROM books WHERE rel_path = 'b.fb2'`).Scan(&idB); err != nil {
		t.Fatal(err)
	}

	return st, New(st, ""), hash, dir, idA, idB
}

func entries(t *testing.T, st *store.Store) []store.QuarantineRecord {
	t.Helper()
	batches, err := st.QuarantineList(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.QuarantineRecord
	for _, b := range batches {
		out = append(out, b.Entries...)
	}
	return out
}

func TestGroupMoveAndRestore(t *testing.T) {
	st, svc, hash, dir, idA, idB := setup(t)
	ctx := context.Background()

	res, err := svc.Group(ctx, hash, idA)
	if err != nil {
		t.Fatalf("Group: %v", err)
	}
	if res.Moved != 1 || len(res.Errors) != 0 {
		t.Fatalf("result = %+v", res)
	}

	// The keeper stays, the other file is gone and lives in quarantine.
	if _, err := os.Stat(filepath.Join(dir, "a.fb2")); err != nil {
		t.Errorf("keeper is missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.fb2")); !os.IsNotExist(err) {
		t.Errorf("moved file still exists: %v", err)
	}

	recs := entries(t, st)
	if len(recs) != 1 {
		t.Fatalf("entries = %+v", recs)
	}
	if recs[0].OriginalPath != filepath.Join(dir, "b.fb2") {
		t.Errorf("original path = %q", recs[0].OriginalPath)
	}
	if _, err := os.Stat(recs[0].QuarantinePath); err != nil {
		t.Errorf("quarantine file: %v", err)
	}

	var missing int
	if err := st.DB().QueryRow(`SELECT missing FROM books WHERE id = ?`, idB).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if missing != 1 {
		t.Errorf("missing = %d, want 1", missing)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM books_fts WHERE books_fts MATCH 'копия'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("fts matches = %d, want 1", n)
	}

	// The last copy is protected.
	if _, err := svc.Book(ctx, idA); err != ErrLastCopy {
		t.Errorf("Book(keeper) err = %v, want ErrLastCopy", err)
	}

	// Restore puts the file back, clears missing and returns the FTS row.
	if err := svc.Restore(ctx, recs[0].ID); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.fb2")); err != nil {
		t.Errorf("restored file: %v", err)
	}
	if err := st.DB().QueryRow(`SELECT missing FROM books WHERE id = ?`, idB).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if missing != 0 {
		t.Errorf("missing after restore = %d", missing)
	}
	if err := st.DB().QueryRow(`SELECT count(*) FROM books_fts WHERE books_fts MATCH 'копия'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("fts matches after restore = %d, want 2", n)
	}
}

func TestBulkQuarantine(t *testing.T) {
	_, svc, _, dir, _, _ := setup(t)
	ctx := context.Background()

	dry, err := svc.Bulk(ctx, "", 300, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Groups != 1 || dry.Files != 1 || dry.Size == 0 {
		t.Fatalf("dry run = %+v", dry)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.fb2")); err != nil {
		t.Errorf("dry run moved a file: %v", err)
	}

	res, err := svc.Bulk(ctx, "", 300, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.BatchID == "" || res.Moved != 1 || !res.Done || res.Remaining != 0 {
		t.Fatalf("bulk = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.fb2")); !os.IsNotExist(err) {
		t.Errorf("file was not moved: %v", err)
	}

	restored, err := svc.RestoreBatch(ctx, res.BatchID, 200)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Moved != 1 {
		t.Errorf("restored = %+v", restored)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.fb2")); err != nil {
		t.Errorf("file not restored: %v", err)
	}
}

func TestRestoreOccupied(t *testing.T) {
	st, svc, hash, dir, idA, _ := setup(t)
	ctx := context.Background()

	if _, err := svc.Group(ctx, hash, idA); err != nil {
		t.Fatal(err)
	}
	recs := entries(t, st)
	if len(recs) != 1 {
		t.Fatal("no entry")
	}

	// Something appeared at the original path: restoring must refuse.
	if err := os.WriteFile(filepath.Join(dir, "b.fb2"), []byte("new file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.Restore(ctx, recs[0].ID); err != ErrOccupied {
		t.Errorf("Restore err = %v, want ErrOccupied", err)
	}
}

func TestChangedFileIsNotMoved(t *testing.T) {
	_, svc, hash, dir, idA, _ := setup(t)
	ctx := context.Background()

	// Change the file after the scan: its stored hash no longer matches.
	if err := os.WriteFile(filepath.Join(dir, "b.fb2"), []byte("edited content"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := svc.Group(ctx, hash, idA)
	if err != nil {
		t.Fatalf("Group: %v", err)
	}
	if res.Moved != 0 || len(res.Errors) != 1 {
		t.Errorf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.fb2")); err != nil {
		t.Errorf("changed file was moved: %v", err)
	}
}
