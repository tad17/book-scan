// Package quarantine moves duplicate files out of the library into a journaled
// quarantine directory. Nothing is ever deleted: every move can be restored.
package quarantine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tad17/book-scan/internal/store"
)

var (
	ErrLastCopy    = errors.New("quarantine: this is the last copy of the book")
	ErrHashChanged = errors.New("quarantine: file content changed, rescan it first")
	ErrOccupied    = errors.New("quarantine: original path is occupied")
)

// Service is safe for concurrent use: moves are serialized.
type Service struct {
	store *store.Store
	dir   string // optional override; empty = <root>/.quarantine
	mu    sync.Mutex
}

// New creates the service. dir may be empty to quarantine inside each root.
func New(st *store.Store, dir string) *Service {
	return &Service{store: st, dir: dir}
}

// Result is the outcome of a move or restore operation.
type Result struct {
	BatchID string   `json:"batchId,omitempty"`
	Moved   int      `json:"moved"`
	Size    int64    `json:"size"`
	Errors  []string `json:"errors,omitempty"`
}

// Book moves one book to quarantine.
func (s *Service) Book(ctx context.Context, bookID int64) (store.QuarantineRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, err := s.store.QuarantineCandidate(ctx, bookID)
	if err != nil {
		return store.QuarantineRecord{}, err
	}
	if b.Missing || b.Status != 0 {
		return store.QuarantineRecord{}, errors.New("quarantine: book is not available")
	}
	if b.Hash == "" {
		return store.QuarantineRecord{}, errors.New("quarantine: book has no content hash")
	}

	others, err := s.store.ActiveHashCopies(ctx, b.Hash, b.ID)
	if err != nil {
		return store.QuarantineRecord{}, err
	}
	if len(others) == 0 {
		return store.QuarantineRecord{}, ErrLastCopy
	}

	return s.move(ctx, b, s.newBatchID())
}

// Group keeps one copy (keepID, or the best one) and quarantines the rest.
func (s *Service) Group(ctx context.Context, hash string, keepID int64) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	copies, err := s.store.ActiveHashCopies(ctx, hash, 0)
	if err != nil {
		return Result{}, err
	}
	if len(copies) < 2 {
		return Result{}, ErrLastCopy
	}

	keep := chooseKeep(copies, keepID)
	if keep == 0 {
		return Result{}, errors.New("quarantine: keepId is not in the group")
	}

	batch := s.newBatchID()
	res := Result{BatchID: batch}
	for _, b := range copies {
		if b.ID == keep {
			continue
		}
		rec, err := s.move(ctx, b, batch)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", b.RelPath, err))
			continue
		}
		res.Moved++
		res.Size += rec.Size
	}
	return res, nil
}

// move re-verifies the file, moves it and records the journal entry.
func (s *Service) move(ctx context.Context, b store.QuarantineCandidate, batch string) (store.QuarantineRecord, error) {
	rec := store.QuarantineRecord{
		BatchID:      batch,
		BookID:       b.ID,
		Hash:         b.Hash,
		Size:         b.Size,
		OriginalPath: b.AbsPath,
	}

	if err := verifyFile(b.AbsPath, b.Hash); err != nil {
		return rec, err
	}

	base := s.dir
	if base == "" {
		base = filepath.Join(b.RootPath, ".quarantine")
	}
	rec.QuarantinePath = filepath.Join(base, batch, fmt.Sprintf("%d-%s", b.ID, filepath.Base(b.AbsPath)))

	if err := moveFile(b.AbsPath, rec.QuarantinePath, b.Hash); err != nil {
		return rec, err
	}

	id, err := s.store.CommitQuarantine(ctx, rec)
	if err != nil {
		// Put the file back; the library must stay consistent with the DB.
		_ = moveFile(rec.QuarantinePath, b.AbsPath, b.Hash)
		return rec, err
	}
	rec.ID = id
	return rec, nil
}

// Restore puts one quarantined file back where it came from.
func (s *Service) Restore(ctx context.Context, entryID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restore(ctx, entryID)
}

func (s *Service) restore(ctx context.Context, entryID int64) error {
	rec, err := s.store.QuarantineEntry(ctx, entryID)
	if err != nil {
		return err
	}
	if rec.State != "stored" {
		return store.ErrAlreadyRestored
	}

	if _, err := os.Stat(rec.OriginalPath); err == nil {
		return ErrOccupied
	}

	if err := verifyFile(rec.QuarantinePath, rec.Hash); err != nil {
		return err
	}
	if err := moveFile(rec.QuarantinePath, rec.OriginalPath, rec.Hash); err != nil {
		return err
	}
	if _, err := s.store.CommitRestore(ctx, entryID); err != nil {
		_ = moveFile(rec.OriginalPath, rec.QuarantinePath, rec.Hash)
		return err
	}
	_ = clearEmptyDirs(rec.QuarantinePath)
	return nil
}

// RestoreBatch restores every stored entry of one batch.
func (s *Service) RestoreBatch(ctx context.Context, batchID string) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := s.store.RestoreByBatch(ctx, batchID)
	if err != nil {
		return Result{}, err
	}
	if len(entries) == 0 {
		return Result{}, errors.New("quarantine: nothing to restore")
	}

	res := Result{BatchID: batchID}
	for _, e := range entries {
		if err := s.restore(ctx, e.ID); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", e.OriginalPath, err))
			continue
		}
		res.Moved++
		res.Size += e.Size
	}
	return res, nil
}

func chooseKeep(copies []store.QuarantineCandidate, keepID int64) int64 {
	if keepID != 0 {
		for _, c := range copies {
			if c.ID == keepID {
				return keepID
			}
		}
		return 0
	}

	best := copies[0]
	for _, c := range copies[1:] {
		switch {
		case c.HasCover && !best.HasCover:
			best = c
		case c.HasCover == best.HasCover && len(c.RelPath) < len(best.RelPath):
			best = c
		}
	}
	return best.ID
}

func verifyFile(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return ErrHashChanged
	}
	return nil
}

// moveFile renames when possible, otherwise copies, verifies and removes.
func moveFile(src, dst, want string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	if err := os.Rename(src, dst); err == nil {
		return nil
	}

	// Cross-volume move: copy first, verify the copy, only then remove.
	tmp := dst + ".part"
	if err := copyFile(src, tmp); err != nil {
		return err
	}
	if err := verifyFile(tmp, want); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Remove(src)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

func clearEmptyDirs(file string) error {
	dir := filepath.Dir(file)
	if err := os.Remove(dir); err != nil {
		return nil // not empty or already gone
	}
	parent := filepath.Dir(dir)
	if filepath.Base(dir) != ".quarantine" {
		_ = os.Remove(parent)
	}
	return nil
}

func (s *Service) newBatchID() string {
	var buf [3]byte
	_, _ = rand.Read(buf[:])
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(buf[:])
}

// BaseDir returns where quarantine lives for a root; used by the UI to explain
// where files go.
func (s *Service) BaseDir(root string) string {
	if s.dir != "" {
		return s.dir
	}
	return filepath.Join(root, ".quarantine")
}
