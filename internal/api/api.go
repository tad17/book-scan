// Package api exposes the HTTP surface: JSON endpoints under /api and the
// embedded single-page site everywhere else.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/sse"

	"github.com/tad17/book-scan/internal/cover"
	"github.com/tad17/book-scan/internal/quarantine"
	"github.com/tad17/book-scan/internal/scan"
	"github.com/tad17/book-scan/internal/store"
)

// Options wires the server together.
type Options struct {
	Store      *store.Store
	Scans      *scan.Runner
	Covers     *cover.Service
	Quarantine *quarantine.Service
	UI         fs.FS // nil when the UI has not been built yet
	Dev        bool
	Version    string
}

type handlers struct {
	store      *store.Store
	scans      *scan.Runner
	covers     *cover.Service
	quarantine *quarantine.Service
	ui         fs.FS
	dev        bool
	version    string
	started    time.Time
}

// New builds the Fiber application.
func New(opts Options) *fiber.App {
	h := &handlers{
		store:      opts.Store,
		scans:      opts.Scans,
		covers:     opts.Covers,
		quarantine: opts.Quarantine,
		ui:         opts.UI,
		dev:        opts.Dev,
		version:    opts.Version,
		started:    time.Now(),
	}

	app := fiber.New(fiber.Config{
		AppName:      "book-scan",
		BodyLimit:    1 << 20,
		ErrorHandler: errorHandler,
	})

	app.Use(recover.New())
	app.Use(localOnly())
	app.Use(requestLog(opts.Dev))

	api := app.Group("/api")
	api.Get("/health", h.health)
	api.Get("/stats", h.stats)
	api.Get("/roots", h.roots)
	api.Post("/roots", h.addRoot)
	api.Delete("/roots/:id", h.removeRoot)
	api.Post("/scans", h.startScan)
	api.Get("/scans", h.listScans)
	api.Get("/scans/:id", h.getScan)
	api.Post("/scans/:id/cancel", h.cancelScan)
	api.Get("/scans/:id/events", h.scanEvents)
	api.Get("/issues", h.issues)
	api.Get("/books", h.books)
	api.Get("/books/:id", h.book)
	api.Get("/books/:id/cover", h.cover)
	api.Post("/books/:id/quarantine", h.quarantineBook)
	api.Post("/books/:id/open", h.openBook)
	api.Post("/books/:id/tags", h.addTag)
	api.Delete("/books/:id/tags/:tagId", h.removeTag)
	api.Get("/facets", h.facets)
	api.Get("/authors", h.authors)
	api.Get("/authors/:id", h.author)
	api.Get("/authors/:id/books", h.authorBooks)
	api.Get("/series", h.seriesList)
	api.Get("/series/gaps", h.seriesGaps)
	api.Get("/series/:id", h.seriesByID)
	api.Get("/series/:id/gaps", h.seriesGap)
	api.Get("/series/:id/books", h.seriesBooks)
	api.Get("/duplicates", h.duplicates)
	api.Post("/duplicates/quarantine", h.quarantineGroup)
	api.Post("/duplicates/quarantine-all", h.quarantineAll)
	api.Get("/quarantine", h.quarantineList)
	api.Post("/quarantine/:id/restore", h.restoreQuarantine)
	api.Post("/quarantine/batch/:batch/restore", h.restoreBatch)
	api.Get("/hashes", h.hashes)

	// Unknown /api routes must not fall through to the SPA shell.
	api.Use(func(c fiber.Ctx) error {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "unknown endpoint"})
	})

	app.Use(h.serveUI)
	return app
}

func (h *handlers) health(c fiber.Ctx) error {
	return c.JSON(fiber.Map{
		"status":  "ok",
		"version": h.version,
		"uptime":  int64(time.Since(h.started).Seconds()),
	})
}

func (h *handlers) stats(c fiber.Ctx) error {
	st, err := h.store.Stats(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(st)
}

func (h *handlers) roots(c fiber.Ctx) error {
	roots, err := h.store.Roots(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": roots})
}

type addRootRequest struct {
	Path string `json:"path"`
}

func (h *handlers) addRoot(c fiber.Ctx) error {
	var req addRootRequest
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return badRequest("invalid JSON: " + err.Error())
	}
	req.Path = strings.TrimSpace(req.Path)
	if req.Path == "" {
		return badRequest("path is required")
	}

	st, err := os.Stat(req.Path)
	if err != nil {
		return badRequest("path is not accessible: " + err.Error())
	}
	if !st.IsDir() {
		return badRequest("path is not a directory")
	}

	root, err := h.store.AddRoot(c.Context(), req.Path)
	if err != nil {
		return err
	}
	return c.Status(http.StatusCreated).JSON(root)
}

func (h *handlers) removeRoot(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	if err := h.store.RemoveRoot(c.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "root not found"})
		}
		return err
	}
	return c.SendStatus(http.StatusNoContent)
}

type startScanRequest struct {
	RootID int64 `json:"rootId"`
	Full   bool  `json:"full"`
	Hash   bool  `json:"hash"`
}

func (h *handlers) startScan(c fiber.Ctx) error {
	if h.scans == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "scanner is not configured"})
	}

	var req startScanRequest
	if body := c.Body(); len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return badRequest("invalid JSON: " + err.Error())
		}
	}

	job, err := h.scans.Start(scan.Request{RootID: req.RootID, Full: req.Full, Hash: req.Hash})
	switch {
	case errors.Is(err, scan.ErrBusy):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": "another scan is running"})
	case errors.Is(err, scan.ErrNoRoots):
		return badRequest("no library roots configured")
	case errors.Is(err, store.ErrNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "root not found"})
	case err != nil:
		return err
	}

	return c.Status(http.StatusAccepted).JSON(job.Snapshot())
}

func (h *handlers) getScan(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}

	if h.scans != nil {
		if job := h.scans.Job(id); job != nil {
			return c.JSON(job.Snapshot())
		}
	}

	row, err := h.store.Scan(c.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "scan not found"})
	}
	if err != nil {
		return err
	}
	return c.JSON(progressFromRow(row))
}

func (h *handlers) listScans(c fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "20"))
	rows, err := h.store.Scans(c.Context(), limit)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": rows})
}

func (h *handlers) cancelScan(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}

	if h.scans == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "scanner is not configured"})
	}
	job := h.scans.Job(id)
	if job == nil {
		// The scan may be running in another process (CLI). Do not pretend to
		// stop it; explain instead.
		if row, err := h.store.Scan(c.Context(), id); err == nil && row.State == "running" {
			return c.Status(http.StatusConflict).JSON(fiber.Map{
				"error": "scan is running in another process (stop it in the console)",
			})
		}
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "scan not found"})
	}

	job.Cancel()
	return c.Status(http.StatusAccepted).JSON(job.Snapshot())
}

func (h *handlers) issues(c fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "100"))
	items, err := h.store.Issues(c.Context(), limit)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items})
}

// scanEvents streams live progress. The SSE middleware sets the headers; the
// job is resolved first so an unknown id still gets a JSON 404.
func (h *handlers) scanEvents(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	if h.scans == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "scanner is not configured"})
	}

	// A live job is owned by this process and is cheap to poll.
	if job := h.scans.Job(id); job != nil {
		return sse.New(sse.Config{
			HeartbeatInterval: 10 * time.Second,
			Handler: func(c fiber.Ctx, stream *sse.Stream) error {
				ticker := time.NewTicker(300 * time.Millisecond)
				defer ticker.Stop()

				for {
					p := job.Snapshot()
					if err := stream.Event(sse.Event{Data: p}); err != nil {
						return err
					}
					if p.State != "running" {
						return nil
					}

					select {
					case <-stream.Done():
						return nil
					case <-ticker.C:
					}
				}
			},
		})(c)
	}

	// A scan started by the CLI (or a previous server run) only exists in the
	// database: stream its persisted counters instead of failing the stream.
	row, err := h.store.Scan(c.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "scan not found"})
	}
	if err != nil {
		return err
	}

	return sse.New(sse.Config{
		HeartbeatInterval: 10 * time.Second,
		Handler: func(c fiber.Ctx, stream *sse.Stream) error {
			p := progressFromRow(row)
			if err := stream.Event(sse.Event{Data: p}); err != nil {
				return err
			}
			if p.State != "running" {
				return nil
			}

			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()

			for {
				select {
				case <-stream.Done():
					return nil
				case <-ticker.C:
				}

				current, err := h.store.Scan(context.Background(), id)
				if err != nil {
					return err
				}
				p := progressFromRow(current)
				if err := stream.Event(sse.Event{Data: p}); err != nil {
					return err
				}
				if p.State != "running" {
					return nil
				}
			}
		},
	})(c)
}

/* ---------- catalog ---------- */

func parseBookFilter(c fiber.Ctx) store.BookFilter {
	limit, _ := strconv.Atoi(c.Query("limit", "24"))
	author, _ := strconv.ParseInt(c.Query("author", "0"), 10, 64)
	series, _ := strconv.ParseInt(c.Query("series", "0"), 10, 64)
	yearFrom, _ := strconv.Atoi(c.Query("yearFrom", "0"))
	yearTo, _ := strconv.Atoi(c.Query("yearTo", "0"))

	return store.BookFilter{
		Query:          c.Query("q"),
		Genre:          c.Query("genre"),
		Lang:           c.Query("lang"),
		Tag:            c.Query("tag"),
		AuthorID:       author,
		SeriesID:       series,
		YearFrom:       yearFrom,
		YearTo:         yearTo,
		Sort:           c.Query("sort", "title"),
		Cursor:         c.Query("cursor"),
		Limit:          limit,
		IncludeMissing: c.Query("missing") == "1",
	}
}

func (h *handlers) books(c fiber.Ctx) error {
	page, err := h.store.ListBooks(c.Context(), parseBookFilter(c))
	if err != nil {
		return err
	}
	return c.JSON(page)
}

func (h *handlers) facets(c fiber.Ctx) error {
	facets, err := h.store.Facets(c.Context(), parseBookFilter(c))
	if err != nil {
		return err
	}
	return c.JSON(facets)
}

func (h *handlers) authors(c fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "50"))
	offset, _ := strconv.Atoi(c.Query("offset", "0"))

	items, total, err := h.store.Authors(c.Context(), c.Query("q"), limit, offset)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items, "total": total})
}

func (h *handlers) author(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	a, err := h.store.AuthorByID(c.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "author not found"})
	}
	if err != nil {
		return err
	}
	return c.JSON(a)
}

func (h *handlers) authorBooks(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}

	f := parseBookFilter(c)
	f.AuthorID = id
	f.Query = ""
	if c.Query("sort") == "" {
		f.Sort = "year"
	}

	page, err := h.store.ListBooks(c.Context(), f)
	if err != nil {
		return err
	}
	return c.JSON(page)
}

func (h *handlers) seriesList(c fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "50"))
	offset, _ := strconv.Atoi(c.Query("offset", "0"))

	items, total, err := h.store.SeriesList(c.Context(), c.Query("q"), limit, offset)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items, "total": total})
}

func (h *handlers) seriesGaps(c fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "50"))
	offset, _ := strconv.Atoi(c.Query("offset", "0"))

	items, total, err := h.store.SeriesGaps(c.Context(), limit, offset)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items, "total": total})
}

func (h *handlers) seriesGap(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	gap, err := h.store.SeriesGapFor(c.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "series not found"})
	}
	if err != nil {
		return err
	}
	return c.JSON(gap)
}

func (h *handlers) seriesByID(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	info, err := h.store.SeriesByID(c.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "series not found"})
	}
	if err != nil {
		return err
	}
	return c.JSON(info)
}

func (h *handlers) seriesBooks(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	limit, _ := strconv.Atoi(c.Query("limit", "200"))
	offset, _ := strconv.Atoi(c.Query("offset", "0"))

	items, err := h.store.SeriesBooks(c.Context(), id, limit, offset)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items})
}

func (h *handlers) duplicates(c fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "20"))
	offset, _ := strconv.Atoi(c.Query("offset", "0"))

	page, err := h.store.Duplicates(c.Context(), c.Query("mode", "hash"), limit, offset)
	if err != nil {
		return err
	}
	return c.JSON(page)
}

func (h *handlers) hashes(c fiber.Ctx) error {
	hashed, total, err := h.store.HashProgress(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"hashed": hashed, "total": total})
}

func (h *handlers) quarantineGroup(c fiber.Ctx) error {
	if h.quarantine == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "quarantine is not configured"})
	}
	var req struct {
		Hash   string `json:"hash"`
		KeepID int64  `json:"keepId"`
	}
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return badRequest("invalid JSON: " + err.Error())
	}
	if req.Hash == "" {
		return badRequest("hash is required")
	}

	res, err := h.quarantine.Group(c.Context(), req.Hash, req.KeepID)
	if err != nil {
		return quarantineError(c, err)
	}
	return c.JSON(res)
}

func (h *handlers) quarantineBook(c fiber.Ctx) error {
	if h.quarantine == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "quarantine is not configured"})
	}
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	rec, err := h.quarantine.Book(c.Context(), id)
	if err != nil {
		return quarantineError(c, err)
	}
	return c.JSON(rec)
}

func (h *handlers) quarantineAll(c fiber.Ctx) error {
	if h.quarantine == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "quarantine is not configured"})
	}

	var req struct {
		BatchID string `json:"batchId"`
		Limit   int    `json:"limit"`
		DryRun  bool   `json:"dryRun"`
	}
	if body := c.Body(); len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return badRequest("invalid JSON: " + err.Error())
		}
	}

	res, err := h.quarantine.Bulk(c.Context(), req.BatchID, req.Limit, req.DryRun)
	if err != nil {
		return quarantineError(c, err)
	}
	return c.JSON(res)
}

func (h *handlers) quarantineList(c fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "20"))
	batches, err := h.store.QuarantineList(c.Context(), limit)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": batches})
}

func (h *handlers) restoreQuarantine(c fiber.Ctx) error {
	if h.quarantine == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "quarantine is not configured"})
	}
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	if err := h.quarantine.Restore(c.Context(), id); err != nil {
		return quarantineError(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

func (h *handlers) restoreBatch(c fiber.Ctx) error {
	if h.quarantine == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "quarantine is not configured"})
	}
	batch := c.Params("batch")
	if batch == "" {
		return badRequest("batch is required")
	}

	var req struct {
		Limit int `json:"limit"`
	}
	if body := c.Body(); len(body) > 0 {
		_ = json.Unmarshal(body, &req)
	}
	res, err := h.quarantine.RestoreBatch(c.Context(), batch, req.Limit)
	if err != nil {
		return quarantineError(c, err)
	}
	return c.JSON(res)
}

func quarantineError(c fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "not found"})
	case errors.Is(err, quarantine.ErrLastCopy),
		errors.Is(err, store.ErrAlreadyRestored),
		errors.Is(err, quarantine.ErrHashChanged),
		errors.Is(err, quarantine.ErrOccupied):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error()})
	default:
		return err
	}
}

func (h *handlers) book(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}

	b, err := h.store.GetBook(c.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "book not found"})
	}
	if err != nil {
		return err
	}
	return c.JSON(b)
}

func (h *handlers) cover(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	if h.covers == nil {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "covers are not configured"})
	}

	width, _ := strconv.Atoi(c.Query("w", "320"))
	file, err := h.covers.Get(c.Context(), id, width)
	switch {
	case errors.Is(err, cover.ErrNoCover):
		c.Set("Cache-Control", "public, max-age=600")
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "no cover"})
	case errors.Is(err, store.ErrNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "book not found"})
	case err != nil:
		return err
	}

	etag := file.ETag
	if c.Get("If-None-Match") == etag {
		return c.SendStatus(http.StatusNotModified)
	}

	data, err := os.ReadFile(file.Path)
	if err != nil {
		return err
	}

	c.Set("Content-Type", "image/jpeg")
	c.Set("Cache-Control", "public, max-age=31536000, immutable")
	c.Set("ETag", etag)
	c.Set("Last-Modified", file.ModTime.UTC().Format(http.TimeFormat))
	return c.Send(data)
}

func (h *handlers) openBook(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}

	var req struct {
		Folder bool `json:"folder"`
	}
	if body := c.Body(); len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return badRequest("invalid JSON: " + err.Error())
		}
	}

	path, err := h.store.BookPath(c.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "book not found"})
	}
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": "file is not available"})
	}

	if err := openPath(path, req.Folder); err != nil {
		return err
	}
	return c.SendStatus(http.StatusNoContent)
}

type addTagRequest struct {
	Name       string   `json:"name"`
	Source     string   `json:"source"`
	Confidence *float64 `json:"confidence"`
}

func (h *handlers) addTag(c fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}

	var req addTagRequest
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return badRequest("invalid JSON: " + err.Error())
	}
	if req.Confidence != nil && (*req.Confidence < 0 || *req.Confidence > 1) {
		return badRequest("confidence must be between 0 and 1")
	}

	tag, err := h.store.AddTag(c.Context(), id, req.Name, req.Source, req.Confidence)
	if err != nil {
		return badRequest(err.Error())
	}
	return c.Status(http.StatusCreated).JSON(tag)
}

func (h *handlers) removeTag(c fiber.Ctx) error {
	bookID, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return badRequest("invalid id")
	}
	tagID, err := strconv.ParseInt(c.Params("tagId"), 10, 64)
	if err != nil {
		return badRequest("invalid tag id")
	}

	err = h.store.RemoveTag(c.Context(), bookID, tagID)
	if errors.Is(err, store.ErrNotFound) {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "tag not found"})
	}
	if err != nil {
		return err
	}
	return c.SendStatus(http.StatusNoContent)
}

func progressFromRow(r store.ScanRow) scan.Progress {
	p := scan.Progress{
		ScanID:    r.ID,
		State:     r.State,
		Mode:      r.Mode,
		Root:      r.RootPath,
		Seen:      r.Seen,
		New:       r.New,
		Updated:   r.Updated,
		Skipped:   r.Skipped,
		Failed:    r.Failed,
		Missing:   r.Missing,
		StartedAt: r.StartedAt,
	}
	if r.FinishedAt != nil {
		p.FinishedAt = *r.FinishedAt
		if p.FinishedAt >= p.StartedAt {
			p.ElapsedMs = (p.FinishedAt - p.StartedAt) * 1000
		}
	}
	// Rows written by older versions did not persist files_seen; every file is
	// counted exactly once, so the sum is exact.
	if p.Seen == 0 {
		p.Seen = p.New + p.Updated + p.Skipped + p.Failed
	}
	if p.ElapsedMs > 0 {
		p.Rate = p.Seen * 1000 / p.ElapsedMs
	}
	return p
}

// serveUI serves the production build. It mimics a static file server with
// directory indexes and a 404 page, but reads from the embedded FS.
func (h *handlers) serveUI(c fiber.Ctx) error {
	if h.ui == nil {
		c.Set("Content-Type", "text/html; charset=utf-8")
		return c.Status(http.StatusServiceUnavailable).SendString(placeholderPage)
	}

	name := strings.TrimPrefix(path.Clean(c.Path()), "/")
	switch {
	case name == "" || name == ".":
		name = "index.html"
	case strings.HasSuffix(c.Path(), "/"):
		name = path.Join(name, "index.html")
	}

	if data, err := fs.ReadFile(h.ui, name); err == nil {
		return sendAsset(c, name, data)
	}

	// /library -> /library/index.html
	if ext := path.Ext(name); ext == "" {
		if data, err := fs.ReadFile(h.ui, path.Join(name, "index.html")); err == nil {
			return sendAsset(c, path.Join(name, "index.html"), data)
		}
	}

	if data, err := fs.ReadFile(h.ui, "404.html"); err == nil {
		c.Set("Content-Type", "text/html; charset=utf-8")
		return c.Status(http.StatusNotFound).Send(data)
	}
	return c.Status(http.StatusNotFound).SendString("404 Not Found")
}

func sendAsset(c fiber.Ctx, name string, data []byte) error {
	ctype := mime.TypeByExtension(path.Ext(name))
	if ctype == "" {
		switch path.Ext(name) {
		case ".js":
			ctype = "text/javascript; charset=utf-8"
		case ".css":
			ctype = "text/css; charset=utf-8"
		case ".html":
			ctype = "text/html; charset=utf-8"
		default:
			ctype = "application/octet-stream"
		}
	}
	c.Set("Content-Type", ctype)
	// The UI is embedded and updated with the binary. A long browser cache
	// would show stale JS/CSS after an upgrade, so always revalidate.
	c.Set("Cache-Control", "no-cache")
	return c.Send(data)
}

// localOnly rejects requests whose Host is not a loopback name. This blocks
// DNS-rebinding attacks against a local tool that can open files.
func localOnly() fiber.Handler {
	return func(c fiber.Ctx) error {
		host := strings.TrimSuffix(strings.ToLower(c.Hostname()), ".")
		switch host {
		case "127.0.0.1", "localhost", "::1", "[::1]":
			return c.Next()
		}
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "local access only"})
	}
}

func requestLog(dev bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		start := time.Now()
		err := c.Next()
		if dev {
			slog.Debug("http",
				"method", c.Method(),
				"path", c.Path(),
				"status", c.Response().StatusCode(),
				"duration", time.Since(start).Round(100*time.Microsecond),
			)
		}
		return err
	}
}

func errorHandler(c fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	msg := http.StatusText(code)

	var fe *fiber.Error
	if errors.As(err, &fe) {
		code = fe.Code
		if fe.Message != "" && code < 500 {
			msg = fe.Message
		} else {
			msg = http.StatusText(code)
		}
	}
	if code >= 500 {
		slog.Error("request failed", "path", c.Path(), "error", err)
	}
	return c.Status(code).JSON(fiber.Map{"error": msg})
}

func badRequest(msg string) error {
	return fiber.NewError(http.StatusBadRequest, msg)
}

// openPath launches the default handler for a book file, or reveals it in the
// file manager. Only reachable from loopback (see localOnly).
func openPath(file string, folder bool) error {
	switch runtime.GOOS {
	case "windows":
		if folder {
			return exec.Command("explorer", "/select,"+file).Start()
		}
		return exec.Command("cmd", "/c", "start", "", file).Start()
	case "darwin":
		if folder {
			return exec.Command("open", "-R", file).Start()
		}
		return exec.Command("open", file).Start()
	default:
		if folder {
			file = filepath.Dir(file)
		}
		return exec.Command("xdg-open", file).Start()
	}
}

const placeholderPage = `<!doctype html>
<html lang="ru"><meta charset="utf-8"><title>book-scan</title>
<body style="font:16px/1.5 system-ui;padding:2rem">
<h1>UI не собран</h1>
<p>Запустите <code>scripts/build.ps1</code> или <code>nue3 build</code> в каталоге <code>web/</code>.</p>
</body></html>`
