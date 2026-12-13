package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gofiber/fiber/v3"

	coverpkg "github.com/tad17/book-scan/internal/cover"
	quarantinepkg "github.com/tad17/book-scan/internal/quarantine"
	scanpkg "github.com/tad17/book-scan/internal/scan"
	"github.com/tad17/book-scan/internal/store"
)

func newTestApp(t *testing.T) *fiber.App {
	t.Helper()
	app, _ := newApp(t)
	return app
}

func newApp(t *testing.T) (*fiber.App, *store.Store) {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	app := New(Options{
		Store:      st,
		Scans:      scanpkg.New(st, scanpkg.Config{Workers: 1, Batch: 10}),
		Covers:     coverpkg.New(st, t.TempDir(), 1),
		Quarantine: quarantinepkg.New(st, ""),
		Version:    "test",
	})
	return app, st
}

func request(t *testing.T, app *fiber.App, method, target string, body string) *http.Response {
	t.Helper()

	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Host = "127.0.0.1:8787"

	resp, err := app.Test(r)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestHealth(t *testing.T) {
	app := newTestApp(t)
	resp := request(t, app, http.MethodGet, "/api/health", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["status"] != "ok" || out["version"] != "test" {
		t.Errorf("unexpected body: %v", out)
	}
}

func TestStats(t *testing.T) {
	app := newTestApp(t)
	resp := request(t, app, http.MethodGet, "/api/stats", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	var stats store.Stats
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if stats.Books != 0 || stats.TotalBytes != 0 {
		t.Errorf("unexpected stats: %+v", stats)
	}
}

func TestRootsCRUD(t *testing.T) {
	app := newTestApp(t)
	dir := t.TempDir()

	body, err := json.Marshal(addRootRequest{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	resp := request(t, app, http.MethodPost, "/api/roots", string(body))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d", resp.StatusCode)
	}

	var root store.Root
	if err := json.NewDecoder(resp.Body).Decode(&root); err != nil {
		t.Fatalf("decode root: %v", err)
	}
	if root.ID == 0 {
		t.Fatal("root id is zero")
	}

	resp = request(t, app, http.MethodGet, "/api/roots", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}

	resp = request(t, app, http.MethodDelete, "/api/roots/"+itoa(root.ID), "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}

	resp = request(t, app, http.MethodDelete, "/api/roots/"+itoa(root.ID), "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete status = %d, want 404", resp.StatusCode)
	}
}

func TestAddRootValidation(t *testing.T) {
	app := newTestApp(t)

	for _, body := range []string{
		`{`,
		`{"path":""}`,
		`{"path":"Z:\\definitely\\missing\\dir"}`,
	} {
		resp := request(t, app, http.MethodPost, "/api/roots", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("body %q: status = %d, want 400", body, resp.StatusCode)
		}

		var out map[string]string
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out["error"] == "" || out["error"] == "Bad Request" {
			t.Errorf("body %q: error message was lost: %q", body, out["error"])
		}
	}
}

func TestLocalOnly(t *testing.T) {
	app := newTestApp(t)

	r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	r.Host = "evil.example.com"
	resp, err := app.Test(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}

func TestUnknownAPI(t *testing.T) {
	app := newTestApp(t)
	resp := request(t, app, http.MethodGet, "/api/nope", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "json") {
		t.Errorf("content-type = %q, want json", ct)
	}
}

func TestScanEndpoints(t *testing.T) {
	app := newTestApp(t)
	dir := t.TempDir()

	book := `<?xml version="1.0" encoding="utf-8"?>
<FictionBook xmlns="http://www.gribuser.ru/xml/fictionbook/2.0">
  <description><title-info>
    <genre>sf</genre><author><first-name>Иван</first-name><last-name>Петров</last-name></author>
    <book-title>Тестовая книга</book-title><lang>ru</lang>
  </title-info></description>
  <body><section><p>` + strings.Repeat("текст ", 500) + `</p></section></body>
</FictionBook>`
	if err := os.WriteFile(filepath.Join(dir, "one.fb2"), []byte(book), 0o644); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(addRootRequest{Path: dir})
	resp := request(t, app, http.MethodPost, "/api/roots", string(body))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add root status = %d", resp.StatusCode)
	}
	var root store.Root
	if err := json.NewDecoder(resp.Body).Decode(&root); err != nil {
		t.Fatal(err)
	}

	resp = request(t, app, http.MethodPost, "/api/scans", `{"rootId":`+itoa(root.ID)+`}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start scan status = %d", resp.StatusCode)
	}
	var p scanpkg.Progress
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	if p.ScanID == 0 {
		t.Fatal("scan id is zero")
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		resp = request(t, app, http.MethodGet, "/api/scans/"+itoa(p.ScanID), "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("get scan status = %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		if p.State != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scan did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if p.State != "done" || p.Seen != 1 || p.New != 1 {
		t.Errorf("progress = %+v", p)
	}

	resp = request(t, app, http.MethodGet, "/api/scans", "")
	var list struct {
		Items []store.ScanRow `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].RootPath != dir {
		t.Errorf("scans = %+v", list.Items)
	}

	resp = request(t, app, http.MethodGet, "/api/issues", "")
	var issues struct {
		Items []store.Issue `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&issues); err != nil {
		t.Fatal(err)
	}
	if len(issues.Items) != 0 {
		t.Errorf("issues = %+v", issues.Items)
	}

	resp = request(t, app, http.MethodPost, "/api/scans", `{"rootId":9999}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown root status = %d", resp.StatusCode)
	}

	// A finished job still streams its final state.
	r := httptest.NewRequest(http.MethodGet, "/api/scans/"+itoa(p.ScanID)+"/events", nil)
	r.Host = "127.0.0.1:8787"
	sseResp, err := app.Test(r, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("sse: %v", err)
	}
	defer sseResp.Body.Close()
	stream, _ := io.ReadAll(sseResp.Body)
	if !strings.Contains(string(stream), "data:") || !strings.Contains(string(stream), `"done"`) {
		t.Errorf("sse stream = %q", stream)
	}
}

func TestCatalogEndpoints(t *testing.T) {
	app, st := newApp(t)
	ctx := context.Background()

	root, err := st.AddRoot(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	records := []store.BookRecord{
		{
			RootID: root.ID, RelPath: "war.fb2", Size: 10, MTime: 1, ScanID: 1,
			Title: "Война и мир", Year: "1869", Lang: "ru",
			Annotation: "<p>Эпопея</p>", AnnotationText: "эпопея о войне",
			Authors: []string{"Лев Толстой"}, Genres: []string{"prose_classic"},
		},
		{
			RootID: root.ID, RelPath: "idiot.fb2", Size: 10, MTime: 1, ScanID: 1,
			Title: "Идиот", Year: "1869", Lang: "ru",
			Authors: []string{"Фёдор Достоевский"}, Genres: []string{"prose_classic"},
		},
	}
	if err := st.WriteBooks(ctx, records); err != nil {
		t.Fatal(err)
	}

	resp := request(t, app, http.MethodGet, "/api/books?sort=title", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}
	var page store.BookPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("page = %+v", page)
	}

	resp = request(t, app, http.MethodGet, "/api/books?q=толстой", "")
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Items[0].Title != "Война и мир" {
		t.Errorf("search page = %+v", page)
	}

	resp = request(t, app, http.MethodGet, "/api/facets", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("facets status = %d", resp.StatusCode)
	}
	var facets store.Facets
	if err := json.NewDecoder(resp.Body).Decode(&facets); err != nil {
		t.Fatal(err)
	}
	if facets.Total != 2 || len(facets.Genres) != 1 || facets.Genres[0].Count != 2 {
		t.Errorf("facets = %+v", facets)
	}

	bookID := page.Items[0].ID
	resp = request(t, app, http.MethodGet, "/api/books/"+itoa(bookID), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("book status = %d", resp.StatusCode)
	}
	var book store.Book
	if err := json.NewDecoder(resp.Body).Decode(&book); err != nil {
		t.Fatal(err)
	}
	if book.Title != "Война и мир" || book.AbsPath == "" || len(book.Tags) != 0 {
		t.Errorf("book = %+v", book)
	}

	// Tags.
	resp = request(t, app, http.MethodPost, "/api/books/"+itoa(bookID)+"/tags", `{"name":"Эпопея"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add tag status = %d", resp.StatusCode)
	}
	var tag store.Tag
	if err := json.NewDecoder(resp.Body).Decode(&tag); err != nil {
		t.Fatal(err)
	}
	if tag.Name != "Эпопея" || tag.Source != "manual" {
		t.Errorf("tag = %+v", tag)
	}

	resp = request(t, app, http.MethodPost, "/api/books/"+itoa(bookID)+"/tags", `{"name":""}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("empty tag status = %d, want 400", resp.StatusCode)
	}

	resp = request(t, app, http.MethodGet, "/api/books/"+itoa(bookID), "")
	if err := json.NewDecoder(resp.Body).Decode(&book); err != nil {
		t.Fatal(err)
	}
	if len(book.Tags) != 1 {
		t.Errorf("book tags = %+v", book.Tags)
	}

	resp = request(t, app, http.MethodDelete, "/api/books/"+itoa(bookID)+"/tags/"+itoa(tag.ID), "")
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("remove tag status = %d", resp.StatusCode)
	}
	resp = request(t, app, http.MethodDelete, "/api/books/"+itoa(bookID)+"/tags/"+itoa(tag.ID), "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("second remove status = %d, want 404", resp.StatusCode)
	}

	// The seeded file does not exist on disk: opening must not launch anything.
	resp = request(t, app, http.MethodPost, "/api/books/"+itoa(bookID)+"/open", `{"folder":true}`)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("open status = %d, want 409", resp.StatusCode)
	}

	resp = request(t, app, http.MethodGet, "/api/books/999999", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing book status = %d, want 404", resp.StatusCode)
	}
}

func TestCoverEndpoint(t *testing.T) {
	app, st := newApp(t)
	ctx := context.Background()
	dir := t.TempDir()

	// A tiny real JPEG inside <binary>.
	img := image.NewRGBA(image.Rect(0, 0, 60, 90))
	for y := 0; y < 90; y++ {
		for x := 0; x < 60; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 2), B: 80, A: 255})
		}
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, nil); err != nil {
		t.Fatal(err)
	}

	book := `<?xml version="1.0" encoding="utf-8"?>
<FictionBook><description><title-info>
  <book-title>С обложкой</book-title>
  <coverpage><image l:href="#cover.jpg"/></coverpage>
</title-info></description>
<body><section><p>текст</p></section></body>
<binary id="cover.jpg" content-type="image/jpeg">` + base64.StdEncoding.EncodeToString(raw.Bytes()) + `</binary>
</FictionBook>`
	if err := os.WriteFile(filepath.Join(dir, "cover.fb2"), []byte(book), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := st.AddRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteBooks(ctx, []store.BookRecord{{
		RootID: root.ID, RelPath: "cover.fb2", Size: 1, MTime: 1, ScanID: 1,
		Title: "С обложкой", CoverID: "cover.jpg",
	}}); err != nil {
		t.Fatal(err)
	}

	page, err := st.ListBooks(ctx, store.BookFilter{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("book not found: %+v %v", page, err)
	}
	bookID := page.Items[0].ID

	resp := request(t, app, http.MethodGet, "/api/books/"+itoa(bookID)+"/cover?w=120", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cover status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/jpeg") {
		t.Errorf("content-type = %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if len(body) == 0 {
		t.Fatal("empty cover body")
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing etag")
	}

	r := httptest.NewRequest(http.MethodGet, "/api/books/"+itoa(bookID)+"/cover?w=120", nil)
	r.Host = "127.0.0.1:8787"
	r.Header.Set("If-None-Match", etag)
	resp2, err := app.Test(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotModified {
		t.Errorf("cached status = %d, want 304", resp2.StatusCode)
	}

	resp = request(t, app, http.MethodGet, "/api/books/999999/cover", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown book status = %d, want 404", resp.StatusCode)
	}
}

func TestPeopleEndpoints(t *testing.T) {
	app, st := newApp(t)
	ctx := context.Background()
	dir := t.TempDir()

	root, err := st.AddRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteBooks(ctx, []store.BookRecord{{
		RootID: root.ID, RelPath: "war.fb2", Size: 10, MTime: 1, ScanID: 1,
		Title: "Война и мир", Year: "1869", Lang: "ru",
		Series: "Война и мир", SeriesNo: "1", SeriesSort: 1,
		Authors: []string{"Лев Толстой"}, Genres: []string{"prose_classic"},
	}}); err != nil {
		t.Fatal(err)
	}

	resp := request(t, app, http.MethodGet, "/api/authors?q=толст", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authors status = %d", resp.StatusCode)
	}
	var authors struct {
		Items []store.AuthorInfo `json:"items"`
		Total int64              `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&authors); err != nil {
		t.Fatal(err)
	}
	if authors.Total != 1 || len(authors.Items) != 1 || authors.Items[0].Books != 1 {
		t.Fatalf("authors = %+v", authors)
	}
	authorID := authors.Items[0].ID

	resp = request(t, app, http.MethodGet, "/api/authors/"+itoa(authorID)+"/books?sort=year", "")
	var page store.BookPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 {
		t.Errorf("author books = %+v", page)
	}

	resp = request(t, app, http.MethodGet, "/api/series?q=война", "")
	var series struct {
		Items []store.SeriesInfo `json:"items"`
		Total int64              `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&series); err != nil {
		t.Fatal(err)
	}
	if series.Total != 1 || len(series.Items) != 1 {
		t.Fatalf("series = %+v", series)
	}

	resp = request(t, app, http.MethodGet, "/api/series/"+itoa(series.Items[0].ID)+"/books", "")
	var books struct {
		Items []store.BookItem `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&books); err != nil {
		t.Fatal(err)
	}
	if len(books.Items) != 1 || books.Items[0].Title != "Война и мир" {
		t.Errorf("series books = %+v", books.Items)
	}

	resp = request(t, app, http.MethodGet, "/api/authors/999999", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing author status = %d, want 404", resp.StatusCode)
	}
}

func TestQuarantineEndpoints(t *testing.T) {
	app, st := newApp(t)
	ctx := context.Background()
	dir := t.TempDir()

	content := []byte(`<FictionBook><description><title-info><book-title>Дубль</book-title></title-info></description></FictionBook>`)
	for _, name := range []string{"a.fb2", "b.fb2"} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	root, err := st.AddRoot(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteBooks(ctx, []store.BookRecord{
		{RootID: root.ID, RelPath: "a.fb2", Size: int64(len(content)), MTime: 1, ScanID: 1, Title: "Копия А", Hash: hash},
		{RootID: root.ID, RelPath: "b.fb2", Size: int64(len(content)), MTime: 2, ScanID: 1, Title: "Копия Б", Hash: hash},
	}); err != nil {
		t.Fatal(err)
	}

	resp := request(t, app, http.MethodPost, "/api/duplicates/quarantine", `{"hash":"`+hash+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("quarantine status = %d", resp.StatusCode)
	}
	var res struct {
		Moved int `json:"moved"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if res.Moved != 1 {
		t.Errorf("moved = %d, want 1", res.Moved)
	}

	resp = request(t, app, http.MethodGet, "/api/quarantine", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}
	var list struct {
		Items []store.QuarantineBatch `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || len(list.Items[0].Entries) != 1 {
		t.Fatalf("batches = %+v", list.Items)
	}
	entryID := list.Items[0].Entries[0].ID

	// Only one copy is left in the library: the group action must refuse.
	resp = request(t, app, http.MethodPost, "/api/duplicates/quarantine", `{"hash":"`+hash+`"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("last copy status = %d, want 409", resp.StatusCode)
	}

	resp = request(t, app, http.MethodPost, "/api/quarantine/"+itoa(entryID)+"/restore", `{}`)
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("restore status = %d", resp.StatusCode)
	}

	resp = request(t, app, http.MethodPost, "/api/quarantine/"+itoa(entryID)+"/restore", `{}`)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("second restore status = %d, want 409", resp.StatusCode)
	}
}

func TestUIWithoutBuild(t *testing.T) {
	app := newTestApp(t)
	resp := request(t, app, http.MethodGet, "/", "")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
}

func TestUI(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	ui := fstest.MapFS{
		"index.html":         {Data: []byte("<h1>home</h1>")},
		"404.html":           {Data: []byte("<h1>missing</h1>")},
		"library/index.html": {Data: []byte("<h1>library</h1>")},
		"app.js":             {Data: []byte("console.log(1)")},
	}
	app := New(Options{Store: st, UI: ui, Version: "test"})

	cases := []struct {
		path   string
		status int
		body   string
	}{
		{"/", http.StatusOK, "home"},
		{"/library/", http.StatusOK, "library"},
		{"/library", http.StatusOK, "library"},
		{"/missing", http.StatusNotFound, "missing"},
	}
	for _, tc := range cases {
		resp := request(t, app, http.MethodGet, tc.path, "")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status = %d, want %d", tc.path, resp.StatusCode, tc.status)
		}
		if !strings.Contains(string(body), tc.body) {
			t.Errorf("%s: body = %q, want to contain %q", tc.path, body, tc.body)
		}
	}

	resp := request(t, app, http.MethodGet, "/app.js", "")
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("content-type = %q", ct)
	}
}

func itoa(n int64) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = digits[n%10]
		n /= 10
	}
	return string(b[i:])
}
