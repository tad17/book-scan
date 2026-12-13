package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
)

// AuthorInfo is one row of the authors index.
type AuthorInfo struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Books int64  `json:"books"`
}

// Authors returns authors with book counts. Filtering happens in Go because
// SQLite's lower()/LIKE do not fold Cyrillic case.
func (s *Store) Authors(ctx context.Context, query string, limit, offset int) ([]AuthorInfo, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT a.id, a.display_name, count(DISTINCT ba.book_id) AS c
		FROM authors a
		JOIN book_authors ba ON ba.author_id = a.id
		JOIN books b ON b.id = ba.book_id AND b.status = 0 AND b.missing = 0
		GROUP BY a.id
		ORDER BY c DESC, a.display_name COLLATE NOCASE, a.id`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	all := []AuthorInfo{}
	for rows.Next() {
		var a AuthorInfo
		if err := rows.Scan(&a.ID, &a.Name, &a.Books); err != nil {
			return nil, 0, err
		}
		all = append(all, a)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	filtered := filterAuthors(all, query)
	total := int64(len(filtered))
	if offset >= len(filtered) {
		return []AuthorInfo{}, total, nil
	}
	end := offset + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	return filtered[offset:end], total, nil
}

func filterAuthors(list []AuthorInfo, query string) []AuthorInfo {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return list
	}
	out := make([]AuthorInfo, 0, len(list))
	for _, a := range list {
		if strings.Contains(strings.ToLower(a.Name), q) {
			out = append(out, a)
		}
	}
	return out
}

// AuthorByID returns one author with the book count.
func (s *Store) AuthorByID(ctx context.Context, id int64) (AuthorInfo, error) {
	var a AuthorInfo
	err := s.db.QueryRowContext(ctx, `
		SELECT a.id, a.display_name, count(DISTINCT ba.book_id)
		FROM authors a
		JOIN book_authors ba ON ba.author_id = a.id
		JOIN books b ON b.id = ba.book_id AND b.status = 0 AND b.missing = 0
		WHERE a.id = ?
		GROUP BY a.id`, id).Scan(&a.ID, &a.Name, &a.Books)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// SeriesGap describes missing numbers in a series.
type SeriesGap struct {
	ID           int64   `json:"id"`
	Title        string  `json:"title"`
	Books        int64   `json:"books"`
	Numbered     int64   `json:"numbered"`
	Max          int64   `json:"max"`
	Missing      []int64 `json:"missing"`
	MissingCount int64   `json:"missingCount"`
}

type seriesNumbers struct {
	title   string
	numbers map[int64]bool
	max     int64
	total   int64
}

// seriesNumberMap collects integer series numbers per series. Decimals and
// numbers outside 1..500 (years, volume ranges) are ignored: they would
// produce meaningless gaps.
func (s *Store) seriesNumberMap(ctx context.Context) (map[int64]*seriesNumbers, error) {
	out := map[int64]*seriesNumbers{}

	rows, err := s.db.QueryContext(ctx, `
		SELECT b.series_id, s.title, CAST(b.series_sort AS INTEGER) AS n
		FROM books b JOIN series s ON s.id = b.series_id
		WHERE b.status = 0 AND b.missing = 0 AND b.series_id IS NOT NULL
		  AND b.series_sort >= 1 AND b.series_sort <= 500
		  AND b.series_sort = CAST(b.series_sort AS INTEGER)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var id, n int64
		var title string
		if err := rows.Scan(&id, &title, &n); err != nil {
			return nil, err
		}
		e, ok := out[id]
		if !ok {
			e = &seriesNumbers{title: title, numbers: map[int64]bool{}}
			out[id] = e
		}
		e.numbers[n] = true
		if n > e.max {
			e.max = n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	counts, err := s.db.QueryContext(ctx, `
		SELECT series_id, count(*) FROM books
		WHERE status = 0 AND missing = 0 AND series_id IS NOT NULL
		GROUP BY series_id`)
	if err != nil {
		return nil, err
	}
	defer counts.Close()
	for counts.Next() {
		var id, c int64
		if err := counts.Scan(&id, &c); err != nil {
			return nil, err
		}
		if e, ok := out[id]; ok {
			e.total = c
		}
	}
	return out, counts.Err()
}

func (e *seriesNumbers) gap(id int64, missingLimit int) (SeriesGap, bool) {
	numbered := int64(len(e.numbers))
	if numbered < 2 || e.max < 2 {
		return SeriesGap{}, false
	}
	// Sparse numbering (an anthology with a few numbers up to 496) is not a
	// gap: at least half of the 1..max range must be present.
	if float64(numbered)/float64(e.max) < 0.5 {
		return SeriesGap{}, false
	}

	g := SeriesGap{ID: id, Title: e.title, Books: e.total, Numbered: numbered, Max: e.max}
	for n := int64(1); n <= e.max; n++ {
		if e.numbers[n] {
			continue
		}
		g.MissingCount++
		if len(g.Missing) < missingLimit {
			g.Missing = append(g.Missing, n)
		}
	}
	return g, g.MissingCount > 0
}

// SeriesGaps lists series with missing numbers, the worst first.
func (s *Store) SeriesGaps(ctx context.Context, limit, offset int) ([]SeriesGap, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	m, err := s.seriesNumberMap(ctx)
	if err != nil {
		return nil, 0, err
	}

	all := []SeriesGap{}
	for id, e := range m {
		if g, ok := e.gap(id, 300); ok {
			all = append(all, g)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].MissingCount != all[j].MissingCount {
			return all[i].MissingCount > all[j].MissingCount
		}
		return all[i].Title < all[j].Title
	})

	total := int64(len(all))
	if offset >= len(all) {
		return []SeriesGap{}, total, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end], total, nil
}

// SeriesGapFor returns gaps of one series.
func (s *Store) SeriesGapFor(ctx context.Context, seriesID int64) (SeriesGap, error) {
	var numbers []int64
	rows, err := s.db.QueryContext(ctx, `
		SELECT CAST(series_sort AS INTEGER) FROM books
		WHERE series_id = ? AND status = 0 AND missing = 0
		  AND series_sort >= 1 AND series_sort <= 500
		  AND series_sort = CAST(series_sort AS INTEGER)`, seriesID)
	if err != nil {
		return SeriesGap{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return SeriesGap{}, err
		}
		numbers = append(numbers, n)
	}
	if err := rows.Err(); err != nil {
		return SeriesGap{}, err
	}

	var title string
	var total int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT s.title, count(b.id) FROM series s LEFT JOIN books b
		ON b.series_id = s.id AND b.status = 0 AND b.missing = 0
		WHERE s.id = ? GROUP BY s.id`, seriesID).Scan(&title, &total); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SeriesGap{}, ErrNotFound
		}
		return SeriesGap{}, err
	}

	e := &seriesNumbers{title: title, numbers: map[int64]bool{}, total: total}
	for _, n := range numbers {
		e.numbers[n] = true
		if n > e.max {
			e.max = n
		}
	}
	g, _ := e.gap(seriesID, 300)
	return g, nil
}

type SeriesInfo struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	Books int64  `json:"books"`
}

// SeriesList returns series with book counts, filtered in Go for Unicode case
// folding.
func (s *Store) SeriesList(ctx context.Context, query string, limit, offset int) ([]SeriesInfo, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.title, count(b.id) AS c
		FROM series s
		JOIN books b ON b.series_id = s.id AND b.status = 0 AND b.missing = 0
		GROUP BY s.id
		ORDER BY c DESC, s.title COLLATE NOCASE, s.id`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	all := []SeriesInfo{}
	for rows.Next() {
		var s SeriesInfo
		if err := rows.Scan(&s.ID, &s.Title, &s.Books); err != nil {
			return nil, 0, err
		}
		all = append(all, s)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	filtered := all
	if q := strings.ToLower(strings.TrimSpace(query)); q != "" {
		filtered = make([]SeriesInfo, 0, len(all))
		for _, s := range all {
			if strings.Contains(strings.ToLower(s.Title), q) {
				filtered = append(filtered, s)
			}
		}
	}

	total := int64(len(filtered))
	if offset >= len(filtered) {
		return []SeriesInfo{}, total, nil
	}
	end := offset + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	return filtered[offset:end], total, nil
}

// SeriesByID returns one series with the book count.
func (s *Store) SeriesByID(ctx context.Context, id int64) (SeriesInfo, error) {
	var info SeriesInfo
	err := s.db.QueryRowContext(ctx, `
		SELECT s.id, s.title, count(b.id)
		FROM series s
		JOIN books b ON b.series_id = s.id AND b.status = 0 AND b.missing = 0
		WHERE s.id = ?
		GROUP BY s.id`, id).Scan(&info.ID, &info.Title, &info.Books)
	if errors.Is(err, sql.ErrNoRows) {
		return info, ErrNotFound
	}
	return info, err
}

// SeriesBooks returns books of a series ordered by their number. Numbered
// books go first; unnumbered ones follow alphabetically.
func (s *Store) SeriesBooks(ctx context.Context, seriesID int64, limit, offset int) ([]BookItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT b.id, b.title, coalesce(b.year,''), coalesce(b.lang,''), b.size, b.missing,
			coalesce(s.title,''), coalesce(b.series_no,''),
			b.cover_binary_id IS NOT NULL AND b.cover_binary_id <> '' AND b.cover_state <> 2
		FROM books b
		LEFT JOIN series s ON s.id = b.series_id
		WHERE b.series_id = ? AND b.status = 0 AND b.missing = 0
		ORDER BY (CASE WHEN coalesce(b.series_sort,0) > 0 THEN 0 ELSE 1 END),
			coalesce(b.series_sort,0), b.series_no, b.title COLLATE NOCASE, b.id
		LIMIT ? OFFSET ?`, seriesID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []BookItem{}
	for rows.Next() {
		var b BookItem
		var missing int
		var hasCover bool
		if err := rows.Scan(&b.ID, &b.Title, &b.Year, &b.Lang, &b.Size, &missing,
			&b.Series, &b.SeriesNo, &hasCover); err != nil {
			return nil, err
		}
		b.Missing = missing != 0
		b.HasCover = hasCover
		b.Hue = hueFor(b.Title, b.ID)
		items = append(items, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachBookMeta(ctx, items); err != nil {
		return nil, err
	}
	return items, nil
}

// AuthorRef is an author link for a book card.
type AuthorRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// authorRefs loads author ids and names for one book.
func (s *Store) authorRefs(ctx context.Context, bookID int64) ([]AuthorRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.id, a.display_name
		FROM book_authors ba JOIN authors a ON a.id = ba.author_id
		WHERE ba.book_id = ? ORDER BY ba.ord`, bookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []AuthorRef{}
	for rows.Next() {
		var a AuthorRef
		if err := rows.Scan(&a.ID, &a.Name); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
