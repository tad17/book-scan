// Package cover extracts FB2 covers on demand, resizes them and keeps the
// results on disk. Nothing here runs during a scan: the base64 <binary>
// payloads are only read when a cover is actually requested.
package cover

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	_ "image/gif"
	_ "image/png"

	_ "golang.org/x/image/bmp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/tad17/book-scan/internal/fb2"
	"github.com/tad17/book-scan/internal/store"
)

// ErrNoCover means the book has no usable cover.
var ErrNoCover = errors.New("cover: not available")

// File is a cached cover image.
type File struct {
	Path    string
	ETag    string
	ModTime time.Time
}

// Service turns <binary> payloads into cached JPEG thumbnails.
type Service struct {
	store *store.Store
	dir   string
	sem   chan struct{}
	group singleflight
}

// New creates the service; cacheDir is %LOCALAPPDATA%\book-scan\covers.
func New(st *store.Store, cacheDir string, workers int) *Service {
	if workers <= 0 {
		workers = min(4, runtime.NumCPU())
	}
	return &Service{
		store: st,
		dir:   cacheDir,
		sem:   make(chan struct{}, workers),
		group: singleflight{},
	}
}

// Get returns a cached JPEG of the requested width, extracting it if needed.
func (s *Service) Get(ctx context.Context, bookID int64, width int) (File, error) {
	width = clampWidth(width)

	info, err := s.store.CoverInfo(ctx, bookID)
	if err != nil {
		return File{}, err
	}
	if info.CoverID == "" || info.Missing {
		return File{}, ErrNoCover
	}

	key := fmt.Sprintf("%d:%d:%d", bookID, info.MTime, width)
	v, err := s.group.do(key, func() (any, error) {
		return s.build(ctx, bookID, info, width)
	})
	if err != nil {
		return File{}, err
	}
	return v.(File), nil
}

func (s *Service) build(ctx context.Context, bookID int64, info store.CoverInfo, width int) (File, error) {
	shard := filepath.Join(s.dir, fmt.Sprintf("%02d", bookID%100))
	if err := os.MkdirAll(shard, 0o755); err != nil {
		return File{}, err
	}

	thumbPath := filepath.Join(shard, fmt.Sprintf("%d-%d-%d.jpg", bookID, info.MTime, width))
	if st, err := os.Stat(thumbPath); err == nil {
		return makeFile(thumbPath, bookID, info.MTime, width, st.ModTime()), nil
	}

	origPath := filepath.Join(shard, fmt.Sprintf("%d-%d.orig", bookID, info.MTime))
	raw, err := os.ReadFile(origPath)
	if err != nil {
		select {
		case s.sem <- struct{}{}:
			defer func() { <-s.sem }()
		case <-ctx.Done():
			return File{}, ctx.Err()
		}

		// Re-check inside the semaphore: another request may have built it.
		if st, err := os.Stat(thumbPath); err == nil {
			return makeFile(thumbPath, bookID, info.MTime, width, st.ModTime()), nil
		}

		raw, err = s.extract(bookID, info)
		if err != nil {
			return File{}, err
		}
		if err := writeAtomic(origPath, raw); err != nil {
			return File{}, err
		}
	}

	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		_ = s.store.SetCoverState(context.Background(), bookID, 2)
		return File{}, fmt.Errorf("cover: decode image: %w", err)
	}

	thumb := resize(img, width)
	if err := writeJPEG(thumbPath, thumb); err != nil {
		return File{}, err
	}

	_ = s.store.SetCoverState(context.Background(), bookID, 1)

	st, err := os.Stat(thumbPath)
	if err != nil {
		return File{}, err
	}
	return makeFile(thumbPath, bookID, info.MTime, width, st.ModTime()), nil
}

func (s *Service) extract(bookID int64, info store.CoverInfo) ([]byte, error) {
	path := filepath.Join(info.RootPath, filepath.FromSlash(info.RelPath))
	data, _, err := fb2.ExtractBinaryFile(path, info.CoverID)
	if err != nil {
		if errors.Is(err, fb2.ErrNoBinary) {
			_ = s.store.SetCoverState(context.Background(), bookID, 2)
			return nil, ErrNoCover
		}
		return nil, err
	}
	return data, nil
}

func clampWidth(w int) int {
	if w <= 0 {
		return 320
	}
	if w < 80 {
		return 80
	}
	if w > 1200 {
		return 1200
	}
	return w
}

// resize scales the image to the requested width, preserving aspect ratio.
// Small images are upscaled only modestly to avoid mush.
func resize(src image.Image, width int) *image.RGBA {
	b := src.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return image.NewRGBA(image.Rect(0, 0, width, width*3/2))
	}

	dstW := width
	if b.Dx() < dstW/2 {
		dstW = b.Dx()
	}
	dstH := b.Dy() * dstW / b.Dx()
	if dstH <= 0 {
		dstH = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	// White background: JPEG has no alpha, and transparent PNG covers would
	// otherwise turn black.
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}

func writeJPEG(path string, img image.Image) error {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 84}); err != nil {
		return err
	}
	return writeAtomic(path, buf.Bytes())
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cover-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func makeFile(path string, bookID, mtime int64, width int, mod time.Time) File {
	h := sha1.Sum([]byte(fmt.Sprintf("%d:%d:%d", bookID, mtime, width)))
	return File{
		Path:    path,
		ETag:    `"` + hex.EncodeToString(h[:8]) + `"`,
		ModTime: mod,
	}
}

// singleflight coalesces concurrent requests for the same cache key.
type singleflight struct {
	mu sync.Mutex
	m  map[string]*flight
}

type flight struct {
	done chan struct{}
	val  any
	err  error
}

func (g *singleflight) do(key string, fn func() (any, error)) (any, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = map[string]*flight{}
	}
	if f, ok := g.m[key]; ok {
		g.mu.Unlock()
		<-f.done
		return f.val, f.err
	}
	f := &flight{done: make(chan struct{})}
	g.m[key] = f
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.m, key)
		g.mu.Unlock()
		close(f.done)
	}()

	f.val, f.err = fn()
	return f.val, f.err
}
