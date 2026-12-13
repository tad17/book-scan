package cover

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"github.com/tad17/book-scan/internal/store"
)

func makeCover(t *testing.T, path string, width, height int) string {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 120, A: 255})
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())

	xml := `<?xml version="1.0" encoding="utf-8"?>
<FictionBook xmlns="http://www.gribuser.ru/xml/fictionbook/2.0" xmlns:l="http://www.w3.org/1999/xlink">
  <description><title-info>
    <book-title>С обложкой</book-title>
    <coverpage><image l:href="#cover.jpg"/></coverpage>
  </title-info></description>
  <body><section><p>текст</p></section></body>
  <binary id="cover.jpg" content-type="image/jpeg">` + encoded + `</binary>
</FictionBook>`

	if err := os.WriteFile(path, []byte(xml), 0o644); err != nil {
		t.Fatal(err)
	}
	return "cover.jpg"
}

func TestGetCover(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rootDir := t.TempDir()
	file := filepath.Join(rootDir, "book.fb2")
	coverID := makeCover(t, file, 300, 450)

	ctx := context.Background()
	root, err := st.AddRoot(ctx, rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteBooks(ctx, []store.BookRecord{{
		RootID: root.ID, RelPath: "book.fb2", Size: 1, MTime: 1, ScanID: 1,
		Title: "С обложкой", CoverID: coverID,
	}}); err != nil {
		t.Fatal(err)
	}

	books, err := st.ListBooks(ctx, store.BookFilter{Query: "обложкой"})
	if err != nil || len(books.Items) != 1 {
		t.Fatalf("book not found: %+v, %v", books, err)
	}
	bookID := books.Items[0].ID

	svc := New(st, filepath.Join(t.TempDir(), "covers"), 1)

	f, err := svc.Get(ctx, bookID, 100)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if f.ETag == "" || f.Path == "" {
		t.Errorf("file = %+v", f)
	}

	data, err := os.ReadFile(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode thumbnail: %v", err)
	}
	if got := img.Bounds().Dx(); got != 100 {
		t.Errorf("thumbnail width = %d, want 100", got)
	}
	if got := img.Bounds().Dy(); got != 150 {
		t.Errorf("thumbnail height = %d, want 150", got)
	}

	// Second call is served from the cache.
	again, err := svc.Get(ctx, bookID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if again.ETag != f.ETag {
		t.Errorf("etag changed: %q vs %q", again.ETag, f.ETag)
	}

	// A different width is a different file.
	big, err := svc.Get(ctx, bookID, 200)
	if err != nil {
		t.Fatal(err)
	}
	if big.Path == f.Path {
		t.Errorf("widths share a file: %s", big.Path)
	}

	var state int
	if err := st.DB().QueryRow(`SELECT cover_state FROM books WHERE id = ?`, bookID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != 1 {
		t.Errorf("cover_state = %d, want 1", state)
	}
}

func TestGetNoCover(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rootDir := t.TempDir()
	file := filepath.Join(rootDir, "plain.fb2")
	if err := os.WriteFile(file, []byte(`<FictionBook><description><title-info><book-title>Без обложки</book-title></title-info></description></FictionBook>`), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	root, _ := st.AddRoot(ctx, rootDir)
	if err := st.WriteBooks(ctx, []store.BookRecord{{
		RootID: root.ID, RelPath: "plain.fb2", Size: 1, MTime: 1, ScanID: 1,
		Title: "Без обложки",
	}}); err != nil {
		t.Fatal(err)
	}

	var id int64
	if err := st.DB().QueryRow(`SELECT id FROM books`).Scan(&id); err != nil {
		t.Fatal(err)
	}

	svc := New(st, filepath.Join(t.TempDir(), "covers"), 1)
	if _, err := svc.Get(ctx, id, 100); err != ErrNoCover {
		t.Errorf("err = %v, want ErrNoCover", err)
	}
	if _, err := svc.Get(ctx, 99999, 100); err != store.ErrNotFound {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}
