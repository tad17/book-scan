package store

import (
	"context"
	"sort"
	"strconv"
	"strings"
)

// DupBook is one copy inside a duplicate group.
type DupBook struct {
	ID       int64    `json:"id"`
	Title    string   `json:"title"`
	Authors  []string `json:"authors,omitempty"`
	RelPath  string   `json:"relPath"`
	RootPath string   `json:"rootPath"`
	Size     int64    `json:"size"`
	HasCover bool     `json:"hasCover"`
	Hue      int      `json:"hue"`
}

// DupGroup is a set of books considered duplicates.
type DupGroup struct {
	Key       string    `json:"key"`
	Title     string    `json:"title"`
	Count     int       `json:"count"`
	TotalSize int64     `json:"totalSize"`
	Wasted    int64     `json:"wasted"`
	Books     []DupBook `json:"books"`
}

// DupPage is one page of duplicate groups plus global counters.
type DupPage struct {
	Items  []DupGroup `json:"items"`
	Groups int64      `json:"groups"`
	Wasted int64      `json:"wasted"`
	Hashed int64      `json:"hashed"`
	Total  int64      `json:"total"`
	Next   int        `json:"next,omitempty"`
}

// DuplicateHashes lists hashes whose groups have the most reclaimable space.
func (s *Store) DuplicateHashes(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT content_hash
		FROM books
		WHERE status = 0 AND missing = 0 AND content_hash IS NOT NULL AND content_hash <> ''
		GROUP BY content_hash
		HAVING count(*) > 1
		ORDER BY sum(size) - max(size) DESC, content_hash
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		out = append(out, hash)
	}
	return out, rows.Err()
}

// DuplicateTotals counts all duplicate groups and the files/size that could be
// moved while keeping one copy per group.
func (s *Store) DuplicateTotals(ctx context.Context) (groups, files, size int64, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT count(*), coalesce(sum(c - 1), 0), coalesce(sum(total - mx), 0)
		FROM (
			SELECT count(*) AS c, sum(size) AS total, max(size) AS mx
			FROM books
			WHERE status = 0 AND missing = 0 AND content_hash IS NOT NULL AND content_hash <> ''
			GROUP BY content_hash
			HAVING count(*) > 1
		)`).Scan(&groups, &files, &size)
	return
}

// HashProgress reports how many books that could have duplicates (same size
// as another book) already have a content hash. Unique sizes cannot be exact
// copies, so they are not hashed and do not count here.
func (s *Store) HashProgress(ctx context.Context) (hashed, total int64, err error) {
	err = s.db.QueryRowContext(ctx, `
		WITH candidates AS (
			SELECT b.id, b.content_hash
			FROM books b
			WHERE b.status = 0 AND b.missing = 0
			  AND b.size IN (
				SELECT size FROM books WHERE status = 0 AND missing = 0
				GROUP BY size HAVING count(*) > 1
			  )
		)
		SELECT count(nullif(content_hash,'')), count(*) FROM candidates`).
		Scan(&hashed, &total)
	return
}

// Duplicates groups books either by content hash (exact copies) or by
// normalized title + first author (likely the same book from different files).
func (s *Store) Duplicates(ctx context.Context, mode string, limit, offset int) (DupPage, error) {
	if mode != "meta" {
		mode = "hash"
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	page := DupPage{Items: []DupGroup{}}
	if hashed, total, err := s.HashProgress(ctx); err != nil {
		return page, err
	} else {
		page.Hashed, page.Total = hashed, total
	}

	if mode == "hash" {
		if err := s.duplicatesByHash(ctx, &page, limit, offset); err != nil {
			return page, err
		}
	} else {
		if err := s.duplicatesByMeta(ctx, &page, limit, offset); err != nil {
			return page, err
		}
	}

	if err := s.attachDuplicates(ctx, page.Items); err != nil {
		return page, err
	}
	if offset+len(page.Items) < int(page.Groups) {
		page.Next = offset + len(page.Items)
	}
	return page, nil
}

func (s *Store) duplicatesByHash(ctx context.Context, page *DupPage, limit, offset int) error {
	if err := s.db.QueryRowContext(ctx, `
		SELECT count(*), coalesce(sum(total - max_size), 0) FROM (
			SELECT content_hash, count(*) AS c, sum(size) AS total, max(size) AS max_size
			FROM books
			WHERE status = 0 AND missing = 0 AND content_hash IS NOT NULL AND content_hash <> ''
			GROUP BY content_hash
			HAVING count(*) > 1
		)`).Scan(&page.Groups, &page.Wasted); err != nil {
		return err
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT content_hash, count(*), sum(size), max(size), group_concat(id)
		FROM books
		WHERE status = 0 AND missing = 0 AND content_hash IS NOT NULL AND content_hash <> ''
		GROUP BY content_hash
		HAVING count(*) > 1
		ORDER BY sum(size) - max(size) DESC, content_hash
		LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var g DupGroup
		var total, maxSize int64
		var ids string
		if err := rows.Scan(&g.Key, &g.Count, &total, &maxSize, &ids); err != nil {
			return err
		}
		g.TotalSize = total
		g.Wasted = total - maxSize
		for _, id := range splitIDs(ids) {
			g.Books = append(g.Books, DupBook{ID: id})
		}
		page.Items = append(page.Items, g)
	}
	return rows.Err()
}

func (s *Store) duplicatesByMeta(ctx context.Context, page *DupPage, limit, offset int) error {
	const from = `
		FROM books b
		LEFT JOIN book_authors ba ON ba.book_id = b.id AND ba.ord = 0
		LEFT JOIN authors a ON a.id = ba.author_id
		WHERE b.status = 0 AND b.missing = 0 AND trim(b.title) <> ''`

	if err := s.db.QueryRowContext(ctx, `
		SELECT count(*), coalesce(sum(total - max_size), 0) FROM (
			SELECT lower(trim(b.title)) AS t, lower(coalesce(a.norm, '')) AS au,
				count(*) AS c, sum(b.size) AS total, max(b.size) AS max_size
			`+from+`
			GROUP BY t, au
			HAVING count(*) > 1
		)`).Scan(&page.Groups, &page.Wasted); err != nil {
		return err
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT lower(trim(b.title)), lower(coalesce(a.norm, '')),
			count(*), sum(b.size), max(b.size), group_concat(b.id)
		`+from+`
		GROUP BY 1, 2
		HAVING count(*) > 1
		ORDER BY sum(b.size) - max(b.size) DESC, 1
		LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var g DupGroup
		var titleKey, authorKey string
		var total, maxSize int64
		var ids string
		if err := rows.Scan(&titleKey, &authorKey, &g.Count, &total, &maxSize, &ids); err != nil {
			return err
		}
		g.Key = titleKey + "|" + authorKey
		g.TotalSize = total
		g.Wasted = total - maxSize
		for _, id := range splitIDs(ids) {
			g.Books = append(g.Books, DupBook{ID: id})
		}
		page.Items = append(page.Items, g)
	}
	return rows.Err()
}

func splitIDs(s string) []int64 {
	parts := strings.Split(s, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		id, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// attachDuplicates fills titles, paths, covers and authors for all group books
// in one query per attribute.
func (s *Store) attachDuplicates(ctx context.Context, groups []DupGroup) error {
	if len(groups) == 0 {
		return nil
	}

	ids := []any{}
	index := map[int64]*DupBook{}
	for gi := range groups {
		for bi := range groups[gi].Books {
			book := &groups[gi].Books[bi]
			ids = append(ids, book.ID)
			index[book.ID] = book
		}
	}
	if len(ids) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")

	rows, err := s.db.QueryContext(ctx, `
		SELECT b.id, b.title, b.size, b.rel_path, r.path,
			b.cover_binary_id IS NOT NULL AND b.cover_binary_id <> '' AND b.cover_state <> 2
		FROM books b JOIN roots r ON r.id = b.root_id
		WHERE b.id IN (`+placeholders+`)`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var title, rel, root string
		var size int64
		var hasCover bool
		if err := rows.Scan(&id, &title, &size, &rel, &root, &hasCover); err != nil {
			return err
		}
		if book, ok := index[id]; ok {
			book.Title = title
			book.Size = size
			book.RelPath = rel
			book.RootPath = root
			book.HasCover = hasCover
			book.Hue = hueFor(title, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	rows2, err := s.db.QueryContext(ctx, `
		SELECT ba.book_id, a.display_name
		FROM book_authors ba JOIN authors a ON a.id = ba.author_id
		WHERE ba.book_id IN (`+placeholders+`)
		ORDER BY ba.ord, a.display_name`, ids...)
	if err != nil {
		return err
	}
	defer rows2.Close()

	for rows2.Next() {
		var id int64
		var name string
		if err := rows2.Scan(&id, &name); err != nil {
			return err
		}
		if book, ok := index[id]; ok {
			book.Authors = append(book.Authors, name)
		}
	}
	if err := rows2.Err(); err != nil {
		return err
	}

	// Group titles: use the shortest non-empty title of the copies.
	for gi := range groups {
		best := ""
		for _, b := range groups[gi].Books {
			if b.Title == "" {
				continue
			}
			if best == "" || len(b.Title) < len(best) {
				best = b.Title
			}
		}
		if best == "" && groups[gi].Key != "" {
			best = groups[gi].Key
		}
		groups[gi].Title = best
		sort.Slice(groups[gi].Books, func(i, j int) bool {
			if groups[gi].Books[i].Size != groups[gi].Books[j].Size {
				return groups[gi].Books[i].Size > groups[gi].Books[j].Size
			}
			return groups[gi].Books[i].Title < groups[gi].Books[j].Title
		})
	}
	return nil
}
