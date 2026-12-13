package store

import (
	"context"
	"fmt"
	"strings"
)

// FileKey identifies a book inside a library root.
type FileKey struct {
	RootID  int64
	RelPath string
}

// FileMeta is the cheap fingerprint used to skip unchanged files.
type FileMeta struct {
	ID     int64
	Size   int64
	MTime  int64
	Status int
	Hash   string
}

// Snapshot returns the current fingerprint of every book.
func (s *Store) Snapshot(ctx context.Context) (map[FileKey]FileMeta, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, root_id, rel_path, size, mtime_ns, status, coalesce(content_hash,'') FROM books`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[FileKey]FileMeta, 1024)
	for rows.Next() {
		var key FileKey
		var meta FileMeta
		if err := rows.Scan(&meta.ID, &key.RootID, &key.RelPath, &meta.Size, &meta.MTime, &meta.Status, &meta.Hash); err != nil {
			return nil, err
		}
		out[key] = meta
	}
	return out, rows.Err()
}

// BookRecord is one parsed (or failed) file ready to be written.
type BookRecord struct {
	RootID         int64
	RelPath        string
	Size           int64
	MTime          int64
	Hash           string
	Title          string
	Lang           string
	Year           string
	Publisher      string
	ISBN           string
	DocumentID     string
	Series         string
	SeriesNo       string
	SeriesSort     float64
	Annotation     string
	AnnotationText string
	CoverID        string
	Authors        []string
	Genres         []string
	Status         int // 0 ok, 1 no description, 2 parse error
	Err            string
	ScanID         int64
	PrevStatus     int // status before this scan; not persisted
}

// WriteBooks upserts a batch of books (and their authors, genres, series and
// FTS rows) in a single transaction. All writes go through one goroutine, so
// SQLite never blocks the parsers.
func (s *Store) WriteBooks(ctx context.Context, items []BookRecord) error {
	if len(items) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	seriesStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO series (title) VALUES (?)
		ON CONFLICT(title) DO UPDATE SET title = excluded.title
		RETURNING id`)
	if err != nil {
		return err
	}
	defer seriesStmt.Close()

	bookStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO books (
			root_id, rel_path, size, mtime_ns, content_hash,
			title, lang, year, publisher, isbn, document_id,
			series_id, series_no, series_sort,
			annotation, annotation_text, cover_binary_id, cover_state,
			status, error, last_seen_at, last_scan_id, missing
		) VALUES (?,?,?,?,?, ?,?,?,?,?,?, ?,?,?, ?,?,?,?, ?,?,unixepoch(),?,0)
		ON CONFLICT(root_id, rel_path) DO UPDATE SET
			size = excluded.size,
			mtime_ns = excluded.mtime_ns,
			content_hash = excluded.content_hash,
			title = excluded.title,
			lang = excluded.lang,
			year = excluded.year,
			publisher = excluded.publisher,
			isbn = excluded.isbn,
			document_id = excluded.document_id,
			series_id = excluded.series_id,
			series_no = excluded.series_no,
			series_sort = excluded.series_sort,
			annotation = excluded.annotation,
			annotation_text = excluded.annotation_text,
			cover_binary_id = excluded.cover_binary_id,
			cover_state = excluded.cover_state,
			status = excluded.status,
			error = excluded.error,
			last_seen_at = unixepoch(),
			last_scan_id = excluded.last_scan_id,
			missing = 0
		RETURNING id`)
	if err != nil {
		return err
	}
	defer bookStmt.Close()

	authorStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO authors (norm, sort_name, display_name) VALUES (?,?,?)
		ON CONFLICT(norm) DO UPDATE SET display_name = excluded.display_name
		RETURNING id`)
	if err != nil {
		return err
	}
	defer authorStmt.Close()

	genreStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO genres (code, title) VALUES (?,?)
		ON CONFLICT(code) DO UPDATE SET title = excluded.title
		RETURNING id`)
	if err != nil {
		return err
	}
	defer genreStmt.Close()

	clearAuthors, err := tx.PrepareContext(ctx, `DELETE FROM book_authors WHERE book_id = ?`)
	if err != nil {
		return err
	}
	defer clearAuthors.Close()

	clearGenres, err := tx.PrepareContext(ctx, `DELETE FROM book_genres WHERE book_id = ?`)
	if err != nil {
		return err
	}
	defer clearGenres.Close()

	addAuthor, err := tx.PrepareContext(ctx, `INSERT INTO book_authors (book_id, author_id, ord) VALUES (?,?,?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	defer addAuthor.Close()

	addGenre, err := tx.PrepareContext(ctx, `INSERT INTO book_genres (book_id, genre_id) VALUES (?,?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	defer addGenre.Close()

	clearFTS, err := tx.PrepareContext(ctx, `DELETE FROM books_fts WHERE rowid = ?`)
	if err != nil {
		return err
	}
	defer clearFTS.Close()

	addFTS, err := tx.PrepareContext(ctx, `INSERT INTO books_fts (rowid, title, authors, annotation) VALUES (?,?,?,?)`)
	if err != nil {
		return err
	}
	defer addFTS.Close()

	addIssue, err := tx.PrepareContext(ctx, `
		INSERT INTO scan_issues (scan_id, root_id, rel_path, kind, message, created_at)
		VALUES (?,?,?,?,?,unixepoch())
		ON CONFLICT(root_id, rel_path) DO UPDATE SET
			scan_id = excluded.scan_id,
			kind = excluded.kind,
			message = excluded.message,
			created_at = excluded.created_at`)
	if err != nil {
		return err
	}
	defer addIssue.Close()

	clearIssue, err := tx.PrepareContext(ctx, `DELETE FROM scan_issues WHERE root_id = ? AND rel_path = ?`)
	if err != nil {
		return err
	}
	defer clearIssue.Close()

	for _, b := range items {
		var seriesID any
		if b.Series != "" {
			var id int64
			if err := seriesStmt.QueryRowContext(ctx, b.Series).Scan(&id); err != nil {
				return fmt.Errorf("store: series %q: %w", b.Series, err)
			}
			seriesID = id
		}

		coverState := 0
		if b.CoverID != "" {
			coverState = 1
		}

		var bookID int64
		if err := bookStmt.QueryRowContext(ctx,
			b.RootID, b.RelPath, b.Size, b.MTime, nullString(b.Hash),
			b.Title, b.Lang, b.Year, b.Publisher, b.ISBN, b.DocumentID,
			seriesID, b.SeriesNo, b.SeriesSort,
			b.Annotation, b.AnnotationText, b.CoverID, coverState,
			b.Status, b.Err, b.ScanID,
		).Scan(&bookID); err != nil {
			return fmt.Errorf("store: book %q: %w", b.RelPath, err)
		}

		if _, err := clearAuthors.ExecContext(ctx, bookID); err != nil {
			return err
		}
		for i, name := range b.Authors {
			var authorID int64
			if err := authorStmt.QueryRowContext(ctx, authorNorm(name), sortName(name), name).Scan(&authorID); err != nil {
				return fmt.Errorf("store: author %q: %w", name, err)
			}
			if _, err := addAuthor.ExecContext(ctx, bookID, authorID, i); err != nil {
				return err
			}
		}

		if _, err := clearGenres.ExecContext(ctx, bookID); err != nil {
			return err
		}
		for _, code := range b.Genres {
			var genreID int64
			if err := genreStmt.QueryRowContext(ctx, code, genreTitle(code)).Scan(&genreID); err != nil {
				return fmt.Errorf("store: genre %q: %w", code, err)
			}
			if _, err := addGenre.ExecContext(ctx, bookID, genreID); err != nil {
				return err
			}
		}

		if _, err := clearFTS.ExecContext(ctx, bookID); err != nil {
			return err
		}
		if b.Status == 0 {
			if _, err := addFTS.ExecContext(ctx, bookID, b.Title, strings.Join(b.Authors, ", "), b.AnnotationText); err != nil {
				return err
			}
		}

		if b.Status != 0 {
			kind := "parse"
			if b.Status == 1 {
				kind = "no-description"
			}
			if _, err := addIssue.ExecContext(ctx, b.ScanID, b.RootID, b.RelPath, kind, b.Err); err != nil {
				return err
			}
		} else if b.PrevStatus != 0 {
			// The file is readable again: drop its old issue.
			if _, err := clearIssue.ExecContext(ctx, b.RootID, b.RelPath); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

// TouchBooks marks unchanged files as seen by the current scan.
func (s *Store) TouchBooks(ctx context.Context, ids []int64, scanID int64) error {
	if len(ids) == 0 {
		return nil
	}

	args := make([]any, 0, len(ids)+1)
	args = append(args, scanID)
	placeholders := make([]string, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}

	_, err := s.db.ExecContext(ctx, `
		UPDATE books SET last_seen_at = unixepoch(), last_scan_id = ?, missing = 0
		WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	return err
}

// MarkMissing flags books of the scanned roots that the scan did not see.
// Their FTS rows are removed: a missing file should not be searchable.
func (s *Store) MarkMissing(ctx context.Context, rootIDs []int64, scanID int64) (int64, error) {
	if len(rootIDs) == 0 {
		return 0, nil
	}

	args := make([]any, 0, len(rootIDs)+1)
	placeholders := make([]string, len(rootIDs))
	for i, id := range rootIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	in := strings.Join(placeholders, ",")
	args = append(args, scanID)

	res, err := s.db.ExecContext(ctx, `
		UPDATE books SET missing = 1
		WHERE missing = 0
		  AND root_id IN (`+in+`)
		  AND (last_scan_id IS NULL OR last_scan_id <> ?)`, args...)
	if err != nil {
		return 0, err
	}

	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM books_fts
		WHERE rowid IN (SELECT id FROM books WHERE missing = 1 AND root_id IN (`+in+`))`,
		args[:len(rootIDs)]...); err != nil {
		return 0, err
	}

	// A file that is gone cannot be a parse problem anymore.
	missingArgs := make([]any, 0, len(rootIDs)*2)
	missingArgs = append(missingArgs, args[:len(rootIDs)]...)
	missingArgs = append(missingArgs, args[:len(rootIDs)]...)
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM scan_issues
		WHERE root_id IN (`+in+`)
		  AND rel_path IN (
			SELECT rel_path FROM books WHERE root_id IN (`+in+`) AND missing = 1
		  )`, missingArgs...); err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// CleanupOrphans drops authors/genres/series that no longer have books.
func (s *Store) CleanupOrphans(ctx context.Context) error {
	stmts := []string{
		`DELETE FROM authors WHERE id NOT IN (SELECT DISTINCT author_id FROM book_authors)`,
		`DELETE FROM genres WHERE id NOT IN (SELECT DISTINCT genre_id FROM book_genres)`,
		`DELETE FROM series WHERE id NOT IN (SELECT DISTINCT series_id FROM books WHERE series_id IS NOT NULL)`,
		`DELETE FROM books_fts WHERE rowid NOT IN (SELECT id FROM books)`,
	}
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func authorNorm(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func sortName(display string) string {
	parts := strings.Fields(display)
	if len(parts) < 2 {
		return display
	}
	last := parts[len(parts)-1]
	return last + ", " + strings.Join(parts[:len(parts)-1], " ")
}

// genreTitle maps the most common FB2 genre codes to Russian labels. Unknown
// codes are shown as-is by the UI.
func genreTitle(code string) string {
	if title, ok := genreTitles[code]; ok {
		return title
	}
	return code
}

// BackfillAuthorNames normalizes whitespace inside author names, which older
// scans stored verbatim from FB2 (double spaces are common).
func (s *Store) BackfillAuthorNames(ctx context.Context) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, display_name FROM authors`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type pair struct {
		id   int64
		name string
		sort string
	}
	var updates []pair
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return 0, err
		}
		if clean := strings.Join(strings.Fields(name), " "); clean != name {
			updates = append(updates, pair{id, clean, sortName(clean)})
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

	stmt, err := tx.PrepareContext(ctx, `UPDATE authors SET display_name = ?, sort_name = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.name, u.sort, u.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(updates)), nil
}

// BackfillGenreTitles refreshes labels after the mapping changes. Titles live
// in the database, so a new mapping must be applied to existing rows too.
func (s *Store) BackfillGenreTitles(ctx context.Context) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, code, coalesce(title,'') FROM genres`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type pair struct {
		id    int64
		title string
	}
	var updates []pair
	for rows.Next() {
		var id int64
		var code, title string
		if err := rows.Scan(&id, &code, &title); err != nil {
			return 0, err
		}
		if want := genreTitle(code); want != title {
			updates = append(updates, pair{id, want})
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

	stmt, err := tx.PrepareContext(ctx, `UPDATE genres SET title = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.title, u.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(updates)), nil
}

var genreTitles = map[string]string{
	"sf":                 "Научная фантастика",
	"fantasy":            "Фэнтези",
	"detective":          "Детектив",
	"thriller":           "Триллер",
	"love":               "Любовный роман",
	"prose_classic":      "Классическая проза",
	"prose_contemporary": "Современная проза",
	"prose_history":      "Историческая проза",
	"prose_war":          "О войне",
	"prose_rus_classic":  "Русская классика",
	"prose_su_classics":  "Советская классика",
	"humor":              "Юмор",
	"adventure":          "Приключения",
	"history":            "История",
	"science":            "Наука",
	"philosophy":         "Философия",
	"religion":           "Религия",
	"psychology":         "Психология",
	"biography":          "Биография",
	"memoirs":            "Мемуары",
	"poetry":             "Поэзия",
	"drama":              "Драматургия",
	"child":              "Детская",
	"children":           "Детская",
	"teen":               "Подростковая",
	"reference":          "Справочная",
	"computers":          "Компьютеры",
	"business":           "Бизнес",
	"home":               "Дом и семья",
	"health":             "Здоровье",
	"sport":              "Спорт",
	"travel":             "Путешествия",
	"military":           "Военная",
	"humor_prose":        "Юмористическая проза",
	"epic":               "Эпос",
	"myth":               "Мифы",
	"sf_history":         "Историческая фантастика",
	"sf_detective":       "Фантастический детектив",
	"det_action":         "Боевик",
	"det_classic":        "Классический детектив",
	"det_irony":          "Иронический детектив",
	"det_political":      "Политический детектив",
	"det_espionage":      "Шпионский детектив",
	"humor_fantasy":      "Юмористическое фэнтези",
	"litrpg":             "ЛитРПГ",
	"sf_fantasy":         "Фэнтези",
	"sf_action":          "Фантастический боевик",
	"sf_etc":             "Фантастика",
	"sf_space":           "Космическая фантастика",
	"sf_cyberpunk":       "Киберпанк",
	"sf_postapocalyptic": "Постапокалипсис",
	"popadanets":         "Попаданцы",
	"alternate_history":  "Альтернативная история",
	"prose_military":     "Военная проза",
	"det_history":        "Исторический детектив",
	"det_hard":           "Крутой детектив",
	"det_psycho":         "Психологический детектив",
	"det_maniac":         "Маньяки",
	"det_short":          "Детективный рассказ",
	"children_sf":        "Детская фантастика",
	"nonfiction":         "Нон-фикшн",
	"religion_esoteric":  "Эзотерика",
	"self_help":          "Саморазвитие",
}
