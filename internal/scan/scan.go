// Package scan walks library roots, parses FB2 metadata with a worker pool and
// writes results through a single batched SQLite writer.
package scan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tad17/book-scan/internal/fb2"
	"github.com/tad17/book-scan/internal/store"
)

// Errors returned by Start.
var (
	ErrBusy    = errors.New("scan: another scan is running")
	ErrNoRoots = errors.New("scan: no library roots configured")
)

// Config tunes the pipeline.
type Config struct {
	Workers int
	Batch   int
	Hash    bool
}

// Request is one scan invocation.
type Request struct {
	RootID int64 // 0 = all enabled roots
	Full   bool  // re-parse unchanged files
	Hash   bool  // compute sha256 for duplicate reports
}

// Progress is the live state of a scan.
type Progress struct {
	ScanID     int64  `json:"scanId"`
	State      string `json:"state"`
	Mode       string `json:"mode"`
	Root       string `json:"root"`
	Seen       int64  `json:"seen"`
	New        int64  `json:"new"`
	Updated    int64  `json:"updated"`
	Skipped    int64  `json:"skipped"`
	Failed     int64  `json:"failed"`
	Missing    int64  `json:"missing"`
	Bytes      int64  `json:"bytes"`
	Current    string `json:"current"`
	StartedAt  int64  `json:"startedAt"`
	FinishedAt int64  `json:"finishedAt,omitempty"`
	ElapsedMs  int64  `json:"elapsedMs"`
	Rate       int64  `json:"rate"`
	Error      string `json:"error,omitempty"`
}

// Job is a running or finished scan.
type Job struct {
	id int64

	mu       sync.Mutex
	progress Progress
	counts   store.Counts
	warnings []string

	started  time.Time
	finished time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

// Snapshot returns a consistent copy of the progress.
func (j *Job) Snapshot() Progress {
	j.mu.Lock()
	defer j.mu.Unlock()

	p := j.progress
	p.New = j.counts.New
	p.Updated = j.counts.Updated
	p.Skipped = j.counts.Skipped
	p.Failed = j.counts.Failed
	p.Missing = j.counts.Missing

	if !j.started.IsZero() {
		end := j.finished
		if end.IsZero() {
			end = time.Now()
		}
		p.ElapsedMs = end.Sub(j.started).Milliseconds()
		if p.ElapsedMs > 0 {
			p.Rate = p.Seen * 1000 / p.ElapsedMs
		}
	}
	if len(j.warnings) > 0 {
		p.Error = strings.Join(j.warnings, "; ")
	}
	return p
}

// Done is closed when the scan has finished.
func (j *Job) Done() <-chan struct{} { return j.done }

// Cancel stops the scan; it is safe to call twice.
func (j *Job) Cancel() {
	if j.cancel != nil {
		j.cancel()
	}
}

func (j *Job) setState(state string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.progress.State = state
}

func (j *Job) seen(rel string, size int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.progress.Current = rel
	j.progress.Bytes += size
	j.progress.Seen++
	j.counts.Seen = j.progress.Seen
}

func (j *Job) touchRoot(root string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.progress.Root = root
}

func (j *Job) add(c store.Counts) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.counts.New += c.New
	j.counts.Updated += c.Updated
	j.counts.Skipped += c.Skipped
	j.counts.Failed += c.Failed
}

func (j *Job) setMissing(n int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.counts.Missing = n
}

func (j *Job) warn(err error) {
	if err == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.warnings) < 20 {
		j.warnings = append(j.warnings, err.Error())
	}
}

// Runner serializes scans: one at a time, all others rejected.
type Runner struct {
	store *store.Store
	cfg   Config

	mu     sync.Mutex
	jobs   map[int64]*Job
	active *Job
}

// New creates a runner. Zero values in cfg fall back to NumCPU / 500.
func New(st *store.Store, cfg Config) *Runner {
	if cfg.Workers <= 0 {
		cfg.Workers = runtime.NumCPU()
	}
	if cfg.Batch <= 0 {
		cfg.Batch = 500
	}
	return &Runner{store: st, cfg: cfg, jobs: map[int64]*Job{}}
}

// Job returns a job by scan id (finished jobs stay available for SSE).
func (r *Runner) Job(id int64) *Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[id]
}

// Start launches a scan in the background.
func (r *Runner) Start(req Request) (*Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.active != nil {
		select {
		case <-r.active.done:
			r.active = nil
		default:
			return nil, ErrBusy
		}
	}

	ctx := context.Background()
	roots, err := r.resolveRoots(ctx, req.RootID)
	if err != nil {
		return nil, err
	}

	mode := "incremental"
	if req.Full {
		mode = "full"
	}
	if r.cfg.Hash {
		req.Hash = true
	}

	var scanRoot int64
	if req.RootID > 0 {
		scanRoot = req.RootID
	}

	id, err := r.store.CreateScan(ctx, scanRoot, mode)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	job := &Job{id: id, cancel: cancel, done: make(chan struct{})}
	job.started = time.Now()
	job.progress = Progress{
		ScanID:    id,
		State:     "running",
		Mode:      mode,
		StartedAt: job.started.Unix(),
	}
	if len(roots) == 1 {
		job.progress.Root = roots[0].Path
	}

	r.jobs[id] = job
	r.active = job

	go r.run(runCtx, job, roots, req)
	return job, nil
}

func (r *Runner) resolveRoots(ctx context.Context, rootID int64) ([]store.Root, error) {
	if rootID > 0 {
		root, err := r.store.Root(ctx, rootID)
		if err != nil {
			return nil, err
		}
		return []store.Root{root}, nil
	}

	all, err := r.store.Roots(ctx)
	if err != nil {
		return nil, err
	}
	var roots []store.Root
	for _, root := range all {
		if root.Enabled {
			roots = append(roots, root)
		}
	}
	if len(roots) == 0 {
		return nil, ErrNoRoots
	}
	return roots, nil
}

type fileJob struct {
	rootID     int64
	relPath    string
	absPath    string
	size       int64
	mtime      int64
	existed    bool
	prevStatus int
}

type result struct {
	rec    store.BookRecord
	skipID int64
}

func (r *Runner) run(ctx context.Context, job *Job, roots []store.Root, req Request) {
	defer close(job.done)
	defer func() {
		r.mu.Lock()
		if r.active == job {
			r.active = nil
		}
		r.mu.Unlock()
	}()

	state := r.pipeline(ctx, job, roots, req)
	job.setState(state)

	job.mu.Lock()
	job.finished = time.Now()
	job.progress.FinishedAt = job.finished.Unix()
	counts, p := job.counts, job.progress
	job.mu.Unlock()

	if err := r.store.FinishScan(context.Background(), job.id, state, counts, p.Current); err != nil {
		job.warn(fmt.Errorf("finish scan: %w", err))
	}
}

func (r *Runner) pipeline(ctx context.Context, job *Job, roots []store.Root, req Request) string {
	if _, err := r.store.BackfillTitles(ctx); err != nil {
		job.warn(err)
	}
	if _, err := r.store.BackfillGenreTitles(ctx); err != nil {
		job.warn(err)
	}
	if _, err := r.store.BackfillAuthorNames(ctx); err != nil {
		job.warn(err)
	}
	if _, err := r.store.BackfillYears(ctx); err != nil {
		job.warn(err)
	}

	snapshot, err := r.store.Snapshot(ctx)
	if err != nil {
		job.warn(err)
		return "failed"
	}

	files := make(chan fileJob, 1024)
	results := make(chan result, 1024)

	var workers sync.WaitGroup
	for i := 0; i < r.cfg.Workers; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for fj := range files {
				rec := r.parseOne(fj, req.Hash, job.id)
				switch {
				case rec.Status != 0:
					job.add(store.Counts{Failed: 1})
				case fj.existed:
					job.add(store.Counts{Updated: 1})
				default:
					job.add(store.Counts{New: 1})
				}
				if err := send(ctx, results, result{rec: rec}); err != nil {
					return
				}
			}
		}()
	}

	writerErr := make(chan error, 1)
	go func() {
		writerErr <- r.writeLoop(job, results)
	}()

	// Persist counters once a second, so a client that reloads the page still
	// sees live numbers and a finished scan survives a restart.
	stopTicker := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopTicker:
				return
			case <-ticker.C:
				job.mu.Lock()
				counts, p := job.counts, job.progress
				job.mu.Unlock()
				_ = r.store.UpdateScan(context.Background(), job.id, counts, p.Current)
			}
		}
	}()

	// Only files that share a size with another book can have an exact copy.
	// Hashing unique sizes would read the whole library for nothing.
	dupSizes := map[int64]bool{}
	if req.Hash {
		sizes := make(map[int64]int, len(snapshot))
		for _, meta := range snapshot {
			if meta.Status == 0 && meta.Size > 0 {
				sizes[meta.Size]++
			}
		}
		for size, n := range sizes {
			if n > 1 {
				dupSizes[size] = true
			}
		}
	}

	walked, walkErrs := r.walk(ctx, job, roots, snapshot, req.Full, req.Hash, dupSizes, files, results)
	close(files)
	workers.Wait()
	close(results)
	close(stopTicker)

	for _, err := range walkErrs {
		job.warn(err)
	}

	if err := <-writerErr; err != nil {
		job.warn(err)
		return "failed"
	}
	if ctx.Err() != nil {
		return "canceled"
	}
	if len(walked) == 0 {
		return "failed"
	}

	// Files that were not seen in this pass are flagged, not deleted. Roots
	// that could not be walked are excluded: their books are still there.
	if missing, err := r.store.MarkMissing(context.Background(), walked, job.id); err != nil {
		job.warn(err)
		return "failed"
	} else {
		job.setMissing(missing)
	}

	if err := r.store.CleanupOrphans(context.Background()); err != nil {
		job.warn(err)
		return "failed"
	}
	if err := r.store.Analyze(context.Background()); err != nil {
		job.warn(err)
	}
	return "done"
}

// walk sends every .fb2 file that needs parsing to the pool and every unchanged
// file straight to the writer. It returns the roots that were walked
// successfully, so missing-file detection never touches an offline root.
func (r *Runner) walk(ctx context.Context, job *Job, roots []store.Root, snapshot map[store.FileKey]store.FileMeta, full, reqHash bool, dupSizes map[int64]bool, files chan<- fileJob, results chan<- result) ([]int64, []error) {
	var walked []int64
	var errs []error

	for _, root := range roots {
		if ctx.Err() != nil {
			return walked, errs
		}
		job.touchRoot(root.Path)

		if err := r.walkRoot(ctx, job, root, snapshot, full, reqHash, dupSizes, files, results); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", root.Path, err))
			continue
		}
		walked = append(walked, root.ID)
	}
	return walked, errs
}

func (r *Runner) walkRoot(ctx context.Context, job *Job, root store.Root, snapshot map[store.FileKey]store.FileMeta, full, reqHash bool, dupSizes map[int64]bool, files chan<- fileJob, results chan<- result) error {
	info, err := os.Stat(root.Path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}

	return filepath.WalkDir(root.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root.Path {
				return err
			}
			return nil // unreadable entry: skip it, the root is still walked
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if d.IsDir() {
			if shouldSkipDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.EqualFold(filepath.Ext(d.Name()), ".fb2") {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return nil
		}

		rel, err := filepath.Rel(root.Path, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		meta, existed := snapshot[store.FileKey{RootID: root.ID, RelPath: rel}]
		// Unchanged files are skipped, except ones that failed to parse and
		// ones that still need a content hash for duplicate detection.
		needHash := reqHash && meta.Hash == "" && dupSizes[meta.Size]
		if !full && existed && meta.Status == 0 && meta.Size == info.Size() && meta.MTime == info.ModTime().UnixNano() && !needHash {
			job.seen(rel, 0)
			job.add(store.Counts{Skipped: 1})
			return send(ctx, results, result{skipID: meta.ID})
		}

		job.seen(rel, info.Size())
		return send(ctx, files, fileJob{
			rootID:     root.ID,
			relPath:    rel,
			absPath:    path,
			size:       info.Size(),
			mtime:      info.ModTime().UnixNano(),
			existed:    existed,
			prevStatus: meta.Status,
		})
	})
}

func shouldSkipDir(name string) bool {
	base := strings.ToLower(name)
	switch base {
	case ".git", "@recycle", "$recycle.bin", "system volume information", ".trash", ".trashes", ".quarantine":
		return true
	}
	return false
}

func send[T any](ctx context.Context, ch chan<- T, v T) error {
	select {
	case ch <- v:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runner) parseOne(fj fileJob, withHash bool, scanID int64) store.BookRecord {
	rec := store.BookRecord{
		RootID:     fj.rootID,
		RelPath:    fj.relPath,
		Size:       fj.size,
		MTime:      fj.mtime,
		ScanID:     scanID,
		PrevStatus: fj.prevStatus,
	}

	desc, err := fb2.ParseFile(fj.absPath)
	if err != nil && strings.Contains(err.Error(), "invalid UTF-8") {
		// Mislabeled windows-1251 is common in old FB2 libraries.
		if d, retryErr := fb2.ParseFileAs(fj.absPath, "windows-1251"); retryErr == nil {
			desc, err = d, nil
		}
	}
	if err != nil {
		if errors.Is(err, fb2.ErrNoDescription) {
			rec.Status = 1
		} else {
			rec.Status = 2
		}
		rec.Err = err.Error()
		return rec
	}

	rec.Title = desc.Title
	if strings.TrimSpace(rec.Title) == "" {
		// Some FB2 files have no <book-title> and no publish <book-name>.
		rec.Title = store.TitleFromPath(fj.relPath)
	}
	rec.Lang = desc.Lang
	rec.Year = desc.Year
	rec.Publisher = desc.Publisher
	rec.ISBN = desc.ISBN
	rec.DocumentID = desc.DocumentID
	rec.Annotation = desc.Annotation
	rec.AnnotationText = desc.AnnotationText
	rec.CoverID = desc.CoverID

	for _, author := range desc.Authors {
		rec.Authors = appendUnique(rec.Authors, author.Display())
	}
	for _, genre := range desc.Genres {
		rec.Genres = appendUnique(rec.Genres, genre)
	}
	if seq, ok := desc.Sequence(); ok {
		rec.Series = seq.Name
		rec.SeriesNo = seq.Number
		rec.SeriesSort = parseSeriesNumber(seq.Number)
	}

	if withHash {
		if hash, err := hashFile(fj.absPath); err == nil {
			rec.Hash = hash
		}
	}

	return rec
}

func appendUnique(list []string, v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return list
	}
	for _, el := range list {
		if strings.EqualFold(el, v) {
			return list
		}
	}
	return append(list, v)
}

func parseSeriesNumber(s string) float64 {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
	if s == "" {
		return 0
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return n
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// writeLoop is the only goroutine that writes to SQLite.
func (r *Runner) writeLoop(job *Job, results <-chan result) error {
	batch := make([]store.BookRecord, 0, r.cfg.Batch)
	touch := make([]int64, 0, r.cfg.Batch)

	var firstErr error

	flush := func() {
		if firstErr != nil {
			batch = batch[:0]
			touch = touch[:0]
			return
		}

		if len(batch) > 0 {
			if err := r.store.WriteBooks(context.Background(), batch); err != nil {
				firstErr = err
				job.Cancel()
			}
		}
		if len(touch) > 0 {
			if err := r.store.TouchBooks(context.Background(), touch, job.id); err != nil {
				firstErr = err
				job.Cancel()
			}
		}

		batch = batch[:0]
		touch = touch[:0]
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case res, ok := <-results:
			if !ok {
				flush()
				return firstErr
			}
			if res.skipID != 0 {
				touch = append(touch, res.skipID)
			} else if res.rec.RelPath != "" {
				batch = append(batch, res.rec)
			}
			if len(batch)+len(touch) >= r.cfg.Batch {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}
