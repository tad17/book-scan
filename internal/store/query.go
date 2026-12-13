package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// BookFilter describes one catalog request.
type BookFilter struct {
	Query          string
	Genre          string
	Lang           string
	Tag            string
	AuthorID       int64
	SeriesID       int64
	YearFrom       int
	YearTo         int
	Sort           string // title | year | added | size
	Cursor         string
	Limit          int
	IncludeMissing bool
}

func (f *BookFilter) normalize() {
	if f.Limit <= 0 {
		f.Limit = 24
	}
	if f.Limit > 100 {
		f.Limit = 100
	}
	switch f.Sort {
	case "year", "added", "size":
	default:
		f.Sort = "title"
	}
	f.Query = strings.TrimSpace(f.Query)
	f.Genre = strings.TrimSpace(f.Genre)
	f.Lang = strings.TrimSpace(f.Lang)
	f.Tag = strings.TrimSpace(f.Tag)
}

// BookItem is one row of the catalog list.
type BookItem struct {
	ID       int64    `json:"id"`
	Title    string   `json:"title"`
	Authors  []string `json:"authors,omitempty"`
	Series   string   `json:"series,omitempty"`
	SeriesNo string   `json:"seriesNo,omitempty"`
	Year     string   `json:"year,omitempty"`
	Lang     string   `json:"lang,omitempty"`
	Genres   []string `json:"genres,omitempty"`
	HasCover bool     `json:"hasCover"`
	Size     int64    `json:"size"`
	Missing  bool     `json:"missing,omitempty"`
	Hue      int      `json:"hue"`
}

// BookPage is one page of results.
type BookPage struct {
	Items []BookItem `json:"items"`
	Total int64      `json:"total"`
	Next  string     `json:"next,omitempty"`
}

// Facet is a filter value with its result count.
type Facet struct {
	Value string `json:"value"`
	Title string `json:"title"`
	Count int64  `json:"count"`
}

// Facets are the filter counters for the current query.
type Facets struct {
	Genres    []Facet `json:"genres"`
	Languages []Facet `json:"languages"`
	Tags      []Facet `json:"tags"`
	YearMin   int     `json:"yearMin"`
	YearMax   int     `json:"yearMax"`
	Total     int64   `json:"total"`
}

// ListBooks returns a page of parsed books.
func (s *Store) ListBooks(ctx context.Context, f BookFilter) (BookPage, error) {
	f.normalize()

	joins, where, args := buildFilters(f, "")

	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM books b`+joins+` WHERE `+where, args...).Scan(&total); err != nil {
		return BookPage{}, fmt.Errorf("store: count books: %w", err)
	}

	if cur, ok := decodeCursor(f.Cursor); ok {
		cond, curArgs := cursorCondition(f.Sort, cur)
		if cond != "" {
			where += " AND " + cond
			args = append(args, curArgs...)
		}
	}

	query := `
		SELECT b.id, b.title, coalesce(b.year,''), coalesce(b.lang,''), b.size, b.missing,
			coalesce(s.title,''), coalesce(b.series_no,''),
			b.cover_binary_id IS NOT NULL AND b.cover_binary_id <> '' AND b.cover_state <> 2
		FROM books b` + sortIndexHint(f) + joins + `
		LEFT JOIN series s ON s.id = b.series_id
		WHERE ` + where + `
		ORDER BY ` + orderBy(f.Sort) + `
		LIMIT ?`
	args = append(args, f.Limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return BookPage{}, fmt.Errorf("store: list books: %w", err)
	}
	defer rows.Close()

	page := BookPage{Items: []BookItem{}, Total: total}
	for rows.Next() {
		var b BookItem
		var missing int
		var hasCover bool
		if err := rows.Scan(&b.ID, &b.Title, &b.Year, &b.Lang, &b.Size, &missing,
			&b.Series, &b.SeriesNo, &hasCover); err != nil {
			return BookPage{}, err
		}
		b.Missing = missing != 0
		b.HasCover = hasCover
		b.Hue = hueFor(b.Title, b.ID)
		page.Items = append(page.Items, b)
	}
	if err := rows.Err(); err != nil {
		return BookPage{}, err
	}

	more := len(page.Items) > f.Limit
	if more {
		page.Items = page.Items[:f.Limit]
	}
	if more && len(page.Items) > 0 {
		last := page.Items[len(page.Items)-1]
		page.Next = encodeCursor(cursorFor(f.Sort, last))
	}

	if err := s.attachBookMeta(ctx, page.Items); err != nil {
		return BookPage{}, err
	}
	return page, nil
}

// GetBook returns the full card for one book.
func (s *Store) GetBook(ctx context.Context, id int64) (Book, error) {
	var b Book
	var missing int
	var hasCover bool
	var rootPath, relPath string

	err := s.db.QueryRowContext(ctx, `
		SELECT b.id, b.title, coalesce(b.year,''), coalesce(b.lang,''), b.size, b.missing,
			coalesce(s.title,''), coalesce(b.series_no,''),
			b.cover_binary_id IS NOT NULL AND b.cover_binary_id <> '' AND b.cover_state <> 2,
			coalesce(b.annotation,''), coalesce(b.publisher,''), coalesce(b.isbn,''),
			coalesce(b.document_id,''), coalesce(b.series_id,0), b.rel_path, r.path, b.mtime_ns,
			b.first_seen_at, b.last_seen_at
		FROM books b
		JOIN roots r ON r.id = b.root_id
		LEFT JOIN series s ON s.id = b.series_id
		WHERE b.id = ?`, id).Scan(
		&b.ID, &b.Title, &b.Year, &b.Lang, &b.Size, &missing,
		&b.Series, &b.SeriesNo, &hasCover,
		&b.Annotation, &b.Publisher, &b.ISBN, &b.DocumentID,
		&b.SeriesID, &relPath, &rootPath, &b.MTime, &b.FirstSeenAt, &b.LastSeenAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Book{}, ErrNotFound
	}
	if err != nil {
		return Book{}, err
	}

	b.Missing = missing != 0
	b.HasCover = hasCover
	b.Hue = hueFor(b.Title, b.ID)
	b.RelPath = relPath
	b.RootPath = rootPath
	b.AbsPath = filepath.Join(rootPath, filepath.FromSlash(relPath))
	b.LangTitle = languageTitle(b.Lang)

	items := []BookItem{b.BookItem}
	if err := s.attachBookMeta(ctx, items); err != nil {
		return Book{}, err
	}
	b.Authors = items[0].Authors
	b.Genres = items[0].Genres

	if refs, err := s.authorRefs(ctx, id); err == nil {
		b.AuthorRefs = refs
	}

	// Genre codes are for filters; the card shows human titles.
	if titles, err := s.genreTitles(ctx, id); err == nil {
		b.GenreTitles = titles
	}

	tags, err := s.BookTags(ctx, id)
	if err != nil {
		return Book{}, err
	}
	b.Tags = tags

	return b, nil
}

func (s *Store) genreTitles(ctx context.Context, bookID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT coalesce(nullif(g.title,''), g.code)
		FROM book_genres bg JOIN genres g ON g.id = bg.genre_id
		WHERE bg.book_id = ? ORDER BY g.code`, bookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return nil, err
		}
		out = append(out, title)
	}
	return out, rows.Err()
}

// Book is the detail view.
type Book struct {
	BookItem
	Annotation  string      `json:"annotation,omitempty"`
	Publisher   string      `json:"publisher,omitempty"`
	ISBN        string      `json:"isbn,omitempty"`
	DocumentID  string      `json:"documentId,omitempty"`
	RelPath     string      `json:"relPath"`
	RootPath    string      `json:"rootPath"`
	AbsPath     string      `json:"path"`
	LangTitle   string      `json:"langTitle,omitempty"`
	GenreTitles []string    `json:"genreTitles,omitempty"`
	SeriesID    int64       `json:"seriesId,omitempty"`
	AuthorRefs  []AuthorRef `json:"authorRefs,omitempty"`
	MTime       int64       `json:"mtime"`
	FirstSeenAt int64       `json:"firstSeenAt"`
	LastSeenAt  int64       `json:"lastSeenAt"`
	Tags        []Tag       `json:"tags"`
}

// Facets returns counters for the current filter state. Each dimension is
// counted without its own filter, so the user can widen a choice.
func (s *Store) Facets(ctx context.Context, f BookFilter) (Facets, error) {
	f.normalize()
	out := Facets{Genres: []Facet{}, Languages: []Facet{}, Tags: []Facet{}}

	geoJoins, geoWhere, geoArgs := buildFilters(f, "genre")
	genres, err := s.facetQuery(ctx, `
		SELECT g.code, coalesce(nullif(g.title,''), g.code), count(DISTINCT b.id)
		FROM books b`+geoJoins+`
		JOIN book_genres bgd ON bgd.book_id = b.id
		JOIN genres g ON g.id = bgd.genre_id
		WHERE `+geoWhere+`
		GROUP BY g.id
		ORDER BY count(DISTINCT b.id) DESC, g.code
		LIMIT 40`, geoArgs)
	if err != nil {
		return out, err
	}
	out.Genres = genres

	langJoins, langWhere, langArgs := buildFilters(f, "lang")
	langs, err := s.facetQuery(ctx, `
		SELECT coalesce(b.lang,''), coalesce(b.lang,''), count(DISTINCT b.id)
		FROM books b`+langJoins+`
		WHERE `+langWhere+` AND coalesce(b.lang,'') <> ''
		GROUP BY b.lang
		ORDER BY count(DISTINCT b.id) DESC, b.lang
		LIMIT 30`, langArgs)
	if err != nil {
		return out, err
	}
	for i := range langs {
		langs[i].Title = languageTitle(langs[i].Value)
	}
	out.Languages = langs

	tagJoins, tagWhere, tagArgs := buildFilters(f, "tag")
	tags, err := s.facetQuery(ctx, `
		SELECT t.name_key, t.name, count(DISTINCT b.id)
		FROM books b`+tagJoins+`
		JOIN book_tags btd ON btd.book_id = b.id
		JOIN tags t ON t.id = btd.tag_id
		WHERE `+tagWhere+`
		GROUP BY t.id
		ORDER BY count(DISTINCT b.id) DESC, t.name
		LIMIT 50`, tagArgs)
	if err != nil {
		return out, err
	}
	out.Tags = tags

	yearJoins, yearWhere, yearArgs := buildFilters(f, "year")
	yearHint := ""
	if yearJoins == "" {
		yearHint = " INDEXED BY books_year_part_idx"
	}
	yearExpr := "CAST(coalesce(nullif(b.year,''),'0') AS INTEGER)"
	if err := s.db.QueryRowContext(ctx, `
		SELECT coalesce(min(`+yearExpr+`), 0), coalesce(max(`+yearExpr+`), 0)
		FROM books b`+yearHint+yearJoins+`
		WHERE `+yearWhere+` AND `+yearExpr+` BETWEEN 1000 AND 2100`, yearArgs...).
		Scan(&out.YearMin, &out.YearMax); err != nil {
		return out, err
	}

	joins, where, args := buildFilters(f, "")
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM books b`+joins+` WHERE `+where, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	return out, nil
}

func (s *Store) facetQuery(ctx context.Context, query string, args []any) ([]Facet, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Facet{}
	for rows.Next() {
		var f Facet
		if err := rows.Scan(&f.Value, &f.Title, &f.Count); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) attachBookMeta(ctx context.Context, items []BookItem) error {
	if len(items) == 0 {
		return nil
	}

	ids := make([]any, len(items))
	index := make(map[int64]int, len(items))
	for i := range items {
		ids[i] = items[i].ID
		index[items[i].ID] = i
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")

	rows, err := s.db.QueryContext(ctx, `
		SELECT ba.book_id, a.display_name
		FROM book_authors ba
		JOIN authors a ON a.id = ba.author_id
		WHERE ba.book_id IN (`+placeholders+`)
		ORDER BY ba.ord, a.display_name`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		if i, ok := index[id]; ok {
			items[i].Authors = append(items[i].Authors, name)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	rows2, err := s.db.QueryContext(ctx, `
		SELECT bg.book_id, g.code
		FROM book_genres bg
		JOIN genres g ON g.id = bg.genre_id
		WHERE bg.book_id IN (`+placeholders+`)
		ORDER BY g.code`, ids...)
	if err != nil {
		return err
	}
	defer rows2.Close()

	for rows2.Next() {
		var id int64
		var code string
		if err := rows2.Scan(&id, &code); err != nil {
			return err
		}
		if i, ok := index[id]; ok {
			items[i].Genres = append(items[i].Genres, code)
		}
	}
	return rows2.Err()
}

// Tag is one tag on a book.
type Tag struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind,omitempty"`
	Source     string   `json:"source,omitempty"`
	Confidence *float64 `json:"confidence,omitempty"`
}

// BookTags lists tags of one book.
func (s *Store) BookTags(ctx context.Context, bookID int64) ([]Tag, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id, t.name, t.kind, bt.source, bt.confidence
		FROM book_tags bt
		JOIN tags t ON t.id = bt.tag_id
		WHERE bt.book_id = ?
		ORDER BY t.name`, bookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Tag{}
	for rows.Next() {
		var t Tag
		var confidence sql.NullFloat64
		if err := rows.Scan(&t.ID, &t.Name, &t.Kind, &t.Source, &confidence); err != nil {
			return nil, err
		}
		if confidence.Valid {
			v := confidence.Float64
			t.Confidence = &v
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AddTag attaches a tag to a book. source is manual, ai or import; confidence
// is optional and mostly for AI results.
func (s *Store) AddTag(ctx context.Context, bookID int64, name, source string, confidence *float64) (Tag, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return Tag{}, errors.New("store: empty tag")
	}
	if len([]rune(name)) > 64 {
		return Tag{}, errors.New("store: tag is too long")
	}
	switch source {
	case "", "manual":
		source = "manual"
	case "ai", "import":
	default:
		return Tag{}, errors.New("store: unknown tag source")
	}

	key := strings.ToLower(name)

	var tagID int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO tags (name, name_key) VALUES (?,?)
		ON CONFLICT(name_key) DO UPDATE SET name = tags.name
		RETURNING id`, name, key).Scan(&tagID)
	if err != nil {
		return Tag{}, err
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO book_tags (book_id, tag_id, source, confidence) VALUES (?,?,?,?)
		ON CONFLICT(book_id, tag_id) DO UPDATE SET
			confidence = coalesce(excluded.confidence, book_tags.confidence),
			source = CASE WHEN book_tags.source = 'manual' THEN 'manual' ELSE excluded.source END`,
		bookID, tagID, source, confidence)
	if err != nil {
		return Tag{}, err
	}

	tags, err := s.BookTags(ctx, bookID)
	if err != nil {
		return Tag{}, err
	}
	for _, t := range tags {
		if t.ID == tagID {
			return t, nil
		}
	}
	return Tag{}, errors.New("store: tag was not attached")
}

// RemoveTag detaches a tag from a book and drops the tag if it becomes orphan.
func (s *Store) RemoveTag(ctx context.Context, bookID, tagID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM book_tags WHERE book_id = ? AND tag_id = ?`, bookID, tagID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_, err = s.db.ExecContext(ctx,
		`DELETE FROM tags WHERE id = ? AND id NOT IN (SELECT tag_id FROM book_tags)`, tagID)
	return err
}

// BackfillYears normalizes years stored by older scans. The WHERE clause only
// matches suspicious values, so the wide books table is barely touched.
func (s *Store) BackfillYears(ctx context.Context) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, year FROM books
		WHERE year <> '' AND (
			length(year) <> 4 OR year GLOB '*[^0-9]*'
			OR CAST(year AS INTEGER) < 1000 OR CAST(year AS INTEGER) > 2100
		)`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type pair struct {
		id   int64
		year string
	}
	var updates []pair
	for rows.Next() {
		var id int64
		var year string
		if err := rows.Scan(&id, &year); err != nil {
			return 0, err
		}
		if clean := cleanYear(year); clean != year {
			updates = append(updates, pair{id, clean})
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(updates) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `UPDATE books SET year = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.year, u.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(updates)), nil
}

var cleanYearRE = regexp.MustCompile(`(?:^|[^0-9])(1[0-9]{3}|20[0-9]{2}|2100)(?:[^0-9]|$)`)

func cleanYear(s string) string {
	if m := cleanYearRE.FindStringSubmatch(s); len(m) > 1 {
		return m[1]
	}
	return ""
}

// CoverInfo is the minimal data needed to extract a cover lazily.
type CoverInfo struct {
	RootPath string
	RelPath  string
	CoverID  string
	MTime    int64
	Missing  bool
}

// CoverInfo returns where a book file lives and which <binary> holds its cover.
func (s *Store) CoverInfo(ctx context.Context, id int64) (CoverInfo, error) {
	var info CoverInfo
	var missing int
	err := s.db.QueryRowContext(ctx, `
		SELECT r.path, b.rel_path, coalesce(b.cover_binary_id,''), b.mtime_ns, b.missing
		FROM books b JOIN roots r ON r.id = b.root_id
		WHERE b.id = ?`, id).
		Scan(&info.RootPath, &info.RelPath, &info.CoverID, &info.MTime, &missing)
	if errors.Is(err, sql.ErrNoRows) {
		return CoverInfo{}, ErrNotFound
	}
	if err != nil {
		return CoverInfo{}, err
	}
	info.Missing = missing != 0
	return info, nil
}

// SetCoverState records the result of a cover extraction: 1 found, 2 failed.
func (s *Store) SetCoverState(ctx context.Context, id int64, state int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE books SET cover_state = ? WHERE id = ?`, state, id)
	return err
}

// TitleFromPath derives a readable title from a relative file path. Used when
// FB2 has no <book-title> at all.
func TitleFromPath(rel string) string {
	rel = filepath.ToSlash(rel)
	base := path.Base(rel)
	base = strings.TrimSuffix(base, path.Ext(base))
	base = strings.ReplaceAll(base, "_", " ")
	return strings.Join(strings.Fields(base), " ")
}

// BackfillTitles gives a filename-derived title to books that have none. It
// touches only rows with an empty title, so it is cheap on every scan.
func (s *Store) BackfillTitles(ctx context.Context) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, rel_path FROM books WHERE trim(title) = ''`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type pair struct {
		id    int64
		title string
	}
	var pairs []pair
	for rows.Next() {
		var id int64
		var rel string
		if err := rows.Scan(&id, &rel); err != nil {
			return 0, err
		}
		if title := TitleFromPath(rel); title != "" {
			pairs = append(pairs, pair{id, title})
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(pairs) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `UPDATE books SET title = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	for _, p := range pairs {
		if _, err := stmt.ExecContext(ctx, p.title, p.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(pairs)), nil
}

// BookPath returns the absolute path of a book file.
func (s *Store) BookPath(ctx context.Context, id int64) (string, error) {
	var root, rel string
	err := s.db.QueryRowContext(ctx, `
		SELECT r.path, b.rel_path FROM books b JOIN roots r ON r.id = b.root_id WHERE b.id = ?`, id).
		Scan(&root, &rel)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(root, filepath.FromSlash(rel)), nil
}

/* ---------- query building ---------- */

// buildFilters turns a filter into JOIN and WHERE fragments. Joins are used
// instead of correlated EXISTS subqueries: on 98k books the difference is
// seconds versus milliseconds for facet counters.
func buildFilters(f BookFilter, skip string) (string, string, []any) {
	parts := []string{"b.status = 0"}
	var joins []string
	var joinArgs, whereArgs []any

	if !f.IncludeMissing {
		parts = append(parts, "b.missing = 0")
	}

	if f.Query != "" && skip != "q" {
		if q := ftsQuery(f.Query); q != "" {
			joins = append(joins, " JOIN (SELECT rowid AS id FROM books_fts WHERE books_fts MATCH ?) fts ON fts.id = b.id")
			joinArgs = append(joinArgs, q)
		}
	}
	if f.Genre != "" && skip != "genre" {
		joins = append(joins, " JOIN book_genres bgf ON bgf.book_id = b.id"+
			" JOIN genres gf ON gf.id = bgf.genre_id AND gf.code = ?")
		joinArgs = append(joinArgs, f.Genre)
	}
	if f.Tag != "" && skip != "tag" {
		joins = append(joins, " JOIN book_tags btf ON btf.book_id = b.id"+
			" JOIN tags tf ON tf.id = btf.tag_id AND tf.name_key = ?")
		joinArgs = append(joinArgs, f.Tag)
	}
	if f.AuthorID > 0 && skip != "author" {
		joins = append(joins, " JOIN book_authors baf ON baf.book_id = b.id AND baf.author_id = ?")
		joinArgs = append(joinArgs, f.AuthorID)
	}
	if f.Lang != "" && skip != "lang" {
		parts = append(parts, "b.lang = ?")
		whereArgs = append(whereArgs, f.Lang)
	}
	if f.SeriesID > 0 && skip != "series" {
		parts = append(parts, "b.series_id = ?")
		whereArgs = append(whereArgs, f.SeriesID)
	}
	if skip != "year" {
		if f.YearFrom > 0 {
			parts = append(parts, "CAST(coalesce(nullif(b.year,''),'0') AS INTEGER) >= ?")
			whereArgs = append(whereArgs, f.YearFrom)
		}
		if f.YearTo > 0 {
			parts = append(parts, "CAST(coalesce(nullif(b.year,''),'0') AS INTEGER) <= ?")
			whereArgs = append(whereArgs, f.YearTo)
		}
	}

	return strings.Join(joins, ""), strings.Join(parts, " AND "), append(joinArgs, whereArgs...)
}

// sortIndexHint picks the order index for an unfiltered browse. With filters
// the planner is left alone: a selective filter is cheaper than walking the
// sort index, and forcing it can turn a rare genre into a full scan.
func sortIndexHint(f BookFilter) string {
	if f.Query != "" || f.Genre != "" || f.Lang != "" || f.Tag != "" ||
		f.AuthorID > 0 || f.SeriesID > 0 || f.YearFrom > 0 || f.YearTo > 0 ||
		f.IncludeMissing {
		return ""
	}
	switch f.Sort {
	case "title":
		return " INDEXED BY books_title_part_idx"
	case "year":
		return " INDEXED BY books_year_part_idx"
	case "size":
		return " INDEXED BY books_size_part_idx"
	}
	return ""
}

func orderBy(sort string) string {
	switch sort {
	case "year":
		return "CAST(coalesce(nullif(b.year,''),'0') AS INTEGER) DESC, b.id DESC"
	case "added":
		return "b.id DESC"
	case "size":
		return "b.size DESC, b.id DESC"
	default:
		return "b.title COLLATE NOCASE ASC, b.id ASC"
	}
}

type cursor struct {
	T  string `json:"t,omitempty"`
	N  int64  `json:"n,omitempty"`
	ID int64  `json:"id"`
}

func encodeCursor(c cursor) string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeCursor(s string) (cursor, bool) {
	if s == "" {
		return cursor{}, false
	}
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cursor{}, false
	}
	var c cursor
	if err := json.Unmarshal(data, &c); err != nil || c.ID == 0 {
		return cursor{}, false
	}
	return c, true
}

func cursorFor(sort string, last BookItem) cursor {
	c := cursor{ID: last.ID}
	switch sort {
	case "year":
		c.N = parseYear(last.Year)
	case "size":
		c.N = last.Size
	case "added":
	default:
		c.T = last.Title
	}
	return c
}

func cursorCondition(sort string, c cursor) (string, []any) {
	switch sort {
	case "year":
		return `(CAST(coalesce(nullif(b.year,''),'0') AS INTEGER) < ?
			OR (CAST(coalesce(nullif(b.year,''),'0') AS INTEGER) = ? AND b.id < ?))`,
			[]any{c.N, c.N, c.ID}
	case "size":
		return `(b.size < ? OR (b.size = ? AND b.id < ?))`, []any{c.N, c.N, c.ID}
	case "added":
		return `b.id < ?`, []any{c.ID}
	default:
		return `(b.title COLLATE NOCASE > ? OR (b.title COLLATE NOCASE = ? AND b.id > ?))`,
			[]any{c.T, c.T, c.ID}
	}
}

// ftsQuery turns free text into safe FTS5 prefix terms.
func ftsQuery(s string) string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == ';' || r == '.'
	})

	terms := make([]string, 0, len(fields))
	for _, f := range fields {
		clean := strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
				return r
			}
			return -1
		}, f)
		if clean == "" {
			continue
		}
		terms = append(terms, `"`+clean+`"*`)
		if len(terms) == 8 {
			break
		}
	}
	return strings.Join(terms, " ")
}

func parseYear(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func hueFor(title string, id int64) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(title))
	_, _ = h.Write([]byte(strconv.FormatInt(id, 10)))
	return int(h.Sum32() % 360)
}

func languageTitle(code string) string {
	names := map[string]string{
		"ru": "Русский", "en": "Английский", "uk": "Украинский", "de": "Немецкий",
		"fr": "Французский", "es": "Испанский", "it": "Итальянский", "pl": "Польский",
		"be": "Белорусский", "bg": "Болгарский", "cs": "Чешский", "sr": "Сербский",
		"lt": "Литовский", "lv": "Латышский", "et": "Эстонский", "ka": "Грузинский",
		"hy": "Армянский", "az": "Азербайджанский", "kk": "Казахский", "uz": "Узбекский",
		"he": "Иврит", "ar": "Арабский", "tr": "Турецкий", "zh": "Китайский",
		"ja": "Японский", "ko": "Корейский", "nl": "Нидерландский", "sv": "Шведский",
		"no": "Норвежский", "fi": "Финский", "da": "Датский", "pt": "Португальский",
		"el": "Греческий", "la": "Латинский", "sla": "Славянский",
	}
	if name, ok := names[strings.ToLower(strings.TrimSpace(code))]; ok {
		return name
	}
	return code
}
