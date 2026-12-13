package api

import (
	"encoding/json"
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

	scanpkg "github.com/tad17/book-scan/internal/scan"
	"github.com/tad17/book-scan/internal/store"
)

func newTestApp(t *testing.T) *fiber.App {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	return New(Options{
		Store:   st,
		Scans:   scanpkg.New(st, scanpkg.Config{Workers: 1, Batch: 10}),
		Version: "test",
	})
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
