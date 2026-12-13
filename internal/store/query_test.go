package store

import (
	"context"
	"path/filepath"
	"testing"
)

func seed(t *testing.T) (*Store, Root) {
	t.Helper()

	st, err := Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	root, err := st.AddRoot(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	books := []BookRecord{
		{
			RootID: root.ID, RelPath: "war.fb2", Size: 300, MTime: 1, ScanID: 1,
			Title: "Война и мир", Year: "1869", Lang: "ru",
			Series: "Война и мир", SeriesNo: "1", SeriesSort: 1,
			AnnotationText: "роман-эпопея о войне", Authors: []string{"Лев Толстой"},
			Genres: []string{"prose_classic", "history"},
		},
		{
			RootID: root.ID, RelPath: "anna.fb2", Size: 200, MTime: 1, ScanID: 1,
			Title: "Анна Каренина", Year: "1877", Lang: "ru",
			AnnotationText: "роман о любви", Authors: []string{"Лев Толстой"},
			Genres: []string{"prose_classic"},
		},
		{
			RootID: root.ID, RelPath: "idiot.fb2", Size: 100, MTime: 1, ScanID: 1,
			Title: "Идиот", Year: "1869", Lang: "en",
			AnnotationText: "translated novel", Authors: []string{"Фёдор Достоевский"},
			Genres: []string{"prose_classic"},
		},
	}
	if err := st.WriteBooks(ctx, books); err != nil {
		t.Fatal(err)
	}
	return st, root
}

func titles(page BookPage) []string {
	out := make([]string, len(page.Items))
	for i, b := range page.Items {
		out[i] = b.Title
	}
	return out
}

func TestListBooks(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	page, err := st.ListBooks(ctx, BookFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 || len(page.Items) != 3 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].Title != "Анна Каренина" {
		t.Errorf("first title = %q (expected alphabetical order)", page.Items[0].Title)
	}
	if got := page.Items[0].Authors; len(got) != 1 || got[0] != "Лев Толстой" {
		t.Errorf("authors = %v", got)
	}
	if page.Items[0].Hue < 0 || page.Items[0].Hue > 359 {
		t.Errorf("hue = %d", page.Items[0].Hue)
	}

	// Genre filter.
	page, err = st.ListBooks(ctx, BookFilter{Genre: "history"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Items[0].Title != "Война и мир" {
		t.Errorf("genre filter = %+v", page)
	}

	// Language filter.
	page, _ = st.ListBooks(ctx, BookFilter{Lang: "en"})
	if page.Total != 1 || page.Items[0].Title != "Идиот" {
		t.Errorf("lang filter = %+v", page)
	}

	// Full-text search over annotations and titles.
	page, _ = st.ListBooks(ctx, BookFilter{Query: "любви"})
	if page.Total != 1 || page.Items[0].Title != "Анна Каренина" {
		t.Errorf("annotation search = %+v", page)
	}
	page, _ = st.ListBooks(ctx, BookFilter{Query: "толстой"})
	if page.Total != 2 {
		t.Errorf("author search total = %d, want 2", page.Total)
	}

	// Year range.
	page, _ = st.ListBooks(ctx, BookFilter{YearFrom: 1870})
	if page.Total != 1 || page.Items[0].Title != "Анна Каренина" {
		t.Errorf("year filter = %+v", page)
	}

	// Sorting.
	page, _ = st.ListBooks(ctx, BookFilter{Sort: "year"})
	if got := titles(page); len(got) != 3 || got[0] != "Анна Каренина" || got[1] != "Идиот" || got[2] != "Война и мир" {
		t.Errorf("year sort = %v", got)
	}
}

func TestListBooksCursor(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	for _, sort := range []string{"title", "year", "size", "added"} {
		seen := map[int64]bool{}
		cursor := ""

		for i := 0; i < 5; i++ {
			page, err := st.ListBooks(ctx, BookFilter{Limit: 1, Sort: sort, Cursor: cursor})
			if err != nil {
				t.Fatalf("%s: %v", sort, err)
			}
			if page.Total != 3 {
				t.Errorf("%s: total = %d", sort, page.Total)
			}
			for _, b := range page.Items {
				if seen[b.ID] {
					t.Fatalf("%s: duplicate book %d on page %d", sort, b.ID, i)
				}
				seen[b.ID] = true
			}
			if page.Next == "" {
				break
			}
			cursor = page.Next
		}

		if len(seen) != 3 {
			t.Errorf("%s: seen %d books, want 3", sort, len(seen))
		}
	}
}

func TestFacets(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	facets, err := st.Facets(ctx, BookFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if facets.Total != 3 {
		t.Errorf("total = %d", facets.Total)
	}
	if facets.YearMin != 1869 || facets.YearMax != 1877 {
		t.Errorf("years = %d..%d", facets.YearMin, facets.YearMax)
	}

	var classic int64
	for _, g := range facets.Genres {
		if g.Value == "prose_classic" {
			classic = g.Count
		}
	}
	if classic != 3 {
		t.Errorf("prose_classic count = %d, want 3", classic)
	}

	var ru int64
	for _, l := range facets.Languages {
		if l.Value == "ru" {
			ru = l.Count
			if l.Title != "Русский" {
				t.Errorf("language title = %q", l.Title)
			}
		}
	}
	if ru != 2 {
		t.Errorf("ru count = %d, want 2", ru)
	}

	// The genre facet is counted without the genre filter itself.
	facets, err = st.Facets(ctx, BookFilter{Genre: "history"})
	if err != nil {
		t.Fatal(err)
	}
	if facets.Total != 1 {
		t.Errorf("filtered total = %d", facets.Total)
	}
	if len(facets.Genres) != 2 {
		t.Errorf("genres for history filter = %+v", facets.Genres)
	}
}

func TestTags(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	page, _ := st.ListBooks(ctx, BookFilter{Query: "война"})
	if len(page.Items) != 1 {
		t.Fatal("seed book not found")
	}
	bookID := page.Items[0].ID

	tag, err := st.AddTag(ctx, bookID, "  Эпопея  ", "ai", ptr(0.82))
	if err != nil {
		t.Fatal(err)
	}
	if tag.Name != "Эпопея" || tag.Source != "ai" || tag.Confidence == nil || *tag.Confidence != 0.82 {
		t.Errorf("tag = %+v", tag)
	}

	// Same tag in another case must not duplicate.
	again, err := st.AddTag(ctx, bookID, "эпопея", "manual", nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != tag.ID {
		t.Errorf("tag id = %d, want %d", again.ID, tag.ID)
	}
	if again.Source != "manual" {
		t.Errorf("source = %q, want manual (manual wins over ai)", again.Source)
	}

	book, err := st.GetBook(ctx, bookID)
	if err != nil {
		t.Fatal(err)
	}
	if len(book.Tags) != 1 || book.Tags[0].Name != "Эпопея" {
		t.Errorf("book tags = %+v", book.Tags)
	}
	if book.AbsPath == "" || book.RootPath == "" {
		t.Errorf("paths are empty: %+v", book)
	}

	// Tag filter and facet.
	page, _ = st.ListBooks(ctx, BookFilter{Tag: "эпопея"})
	if page.Total != 1 {
		t.Errorf("tag filter total = %d", page.Total)
	}
	facets, _ := st.Facets(ctx, BookFilter{})
	if len(facets.Tags) != 1 || facets.Tags[0].Count != 1 {
		t.Errorf("tag facets = %+v", facets.Tags)
	}

	if err := st.RemoveTag(ctx, bookID, tag.ID); err != nil {
		t.Fatal(err)
	}
	book, _ = st.GetBook(ctx, bookID)
	if len(book.Tags) != 0 {
		t.Errorf("tags after remove = %+v", book.Tags)
	}
	if err := st.RemoveTag(ctx, bookID, tag.ID); err != ErrNotFound {
		t.Errorf("second remove err = %v", err)
	}
}

func TestTitleFromPath(t *testing.T) {
	cases := map[string]string{
		"books/war.fb2":                        "war",
		"a/b/Война_и_мир.fb2":                  "Война и мир",
		"Gromov_Vasilev_Antarktida_online.fb2": "Gromov Vasilev Antarktida online",
		"dir.with.dots/Strange.Name.fb2":       "Strange.Name",
		"Сборник (2015).fb2":                   "Сборник (2015)",
	}
	for in, want := range cases {
		if got := TitleFromPath(in); got != want {
			t.Errorf("TitleFromPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBackfillTitles(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	if _, err := st.db.ExecContext(ctx, `UPDATE books SET title = '' WHERE rel_path = 'anna.fb2'`); err != nil {
		t.Fatal(err)
	}

	n, err := st.BackfillTitles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("backfilled %d rows, want 1", n)
	}

	var title string
	if err := st.db.QueryRowContext(ctx, `SELECT title FROM books WHERE rel_path = 'anna.fb2'`).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "anna" {
		t.Errorf("title = %q", title)
	}

	if n, _ := st.BackfillTitles(ctx); n != 0 {
		t.Errorf("second backfill touched %d rows", n)
	}
}

func TestDuplicates(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	// Two different files with the same content hash.
	if _, err := st.db.ExecContext(ctx, `UPDATE books SET content_hash = 'aaa' WHERE rel_path IN ('war.fb2','anna.fb2')`); err != nil {
		t.Fatal(err)
	}
	// A metadata duplicate: same title and author.
	if err := st.WriteBooks(ctx, []BookRecord{{
		RootID: 1, RelPath: "idiot-copy.fb2", Size: 100, MTime: 1, ScanID: 1,
		Title: "Идиот", Year: "1869", Lang: "en",
		Authors: []string{"Фёдор Достоевский"}, Genres: []string{"prose_classic"},
	}}); err != nil {
		t.Fatal(err)
	}

	page, err := st.Duplicates(ctx, "hash", 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Groups != 1 || len(page.Items) != 1 {
		t.Fatalf("hash groups = %+v", page)
	}
	if page.Items[0].Count != 2 || page.Items[0].Wasted != 200 {
		t.Errorf("hash group = %+v", page.Items[0])
	}
	if len(page.Items[0].Books) != 2 || page.Items[0].Books[0].Title == "" {
		t.Errorf("hash books = %+v", page.Items[0].Books)
	}
	if page.Total != 2 || page.Hashed != 0 {
		t.Errorf("progress = %d/%d, want 0/2 (only size collisions are hashed)", page.Hashed, page.Total)
	}

	page, err = st.Duplicates(ctx, "meta", 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Groups != 1 || len(page.Items) != 1 {
		t.Fatalf("meta groups = %+v", page)
	}
	if page.Items[0].Count != 2 || page.Items[0].Title != "Идиот" {
		t.Errorf("meta group = %+v", page.Items[0])
	}
	if page.Items[0].Wasted != 100 {
		t.Errorf("meta wasted = %d, want 100", page.Items[0].Wasted)
	}
}

func TestDuplicateTotals(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	if _, err := st.db.ExecContext(ctx, `UPDATE books SET content_hash = 'aaa' WHERE rel_path IN ('war.fb2','anna.fb2')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE books SET content_hash = 'bbb' WHERE rel_path = 'idiot.fb2'`); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteBooks(ctx, []BookRecord{{
		RootID: 1, RelPath: "idiot-copy.fb2", Size: 100, MTime: 1, ScanID: 1, Hash: "bbb",
		Title: "Идиот (копия)",
	}}); err != nil {
		t.Fatal(err)
	}

	groups, files, size, err := st.DuplicateTotals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if groups != 2 || files != 2 || size != 300 {
		t.Errorf("groups=%d files=%d size=%d, want 2/2/300", groups, files, size)
	}

	hashes, err := st.DuplicateHashes(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hashes) != 2 || hashes[0] != "aaa" {
		t.Errorf("hashes = %v", hashes)
	}
}

func TestSeriesGaps(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	if err := st.WriteBooks(ctx, []BookRecord{
		{RootID: 1, RelPath: "war3.fb2", Size: 10, MTime: 1, ScanID: 1,
			Title: "Война и мир. Том 3", Series: "Война и мир", SeriesNo: "3", SeriesSort: 3},
		{RootID: 1, RelPath: "war5.fb2", Size: 10, MTime: 1, ScanID: 1,
			Title: "Война и мир. Том 5", Series: "Война и мир", SeriesNo: "5", SeriesSort: 5},
	}); err != nil {
		t.Fatal(err)
	}

	gaps, total, err := st.SeriesGaps(ctx, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(gaps) != 1 {
		t.Fatalf("gaps = %+v, total=%d", gaps, total)
	}
	g := gaps[0]
	if g.Numbered != 3 || g.Max != 5 || g.MissingCount != 2 ||
		len(g.Missing) != 2 || g.Missing[0] != 2 || g.Missing[1] != 4 {
		t.Errorf("gap = %+v", g)
	}

	one, err := st.SeriesGapFor(ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if one.MissingCount != 2 || one.Max != 5 {
		t.Errorf("one = %+v", one)
	}

	// A series with a single numbered book produces no noise.
	if err := st.WriteBooks(ctx, []BookRecord{{
		RootID: 1, RelPath: "single.fb2", Size: 10, MTime: 1, ScanID: 1,
		Title: "Одинокий том", Series: "Одиночная", SeriesNo: "7", SeriesSort: 7,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, total, _ := st.SeriesGaps(ctx, 10, 0); total != 1 {
		t.Errorf("total after single = %d, want 1", total)
	}
}

func TestAuthorsAndSeries(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	authors, total, err := st.Authors(ctx, "толст", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(authors) != 1 || authors[0].Books != 2 {
		t.Errorf("authors = %+v, total=%d", authors, total)
	}

	all, total, err := st.Authors(ctx, "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(all) != 2 || all[0].Books < all[1].Books {
		t.Errorf("all authors = %+v, total=%d", all, total)
	}

	author, err := st.AuthorByID(ctx, authors[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if author.Name != "Лев Толстой" || author.Books != 2 {
		t.Errorf("author = %+v", author)
	}

	series, total, err := st.SeriesList(ctx, "война", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(series) != 1 || series[0].Books != 1 {
		t.Errorf("series = %+v, total=%d", series, total)
	}

	books, err := st.SeriesBooks(ctx, series[0].ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 1 || books[0].Title != "Война и мир" {
		t.Errorf("series books = %+v", books)
	}

	// Book detail links back to the series and authors.
	page, _ := st.ListBooks(ctx, BookFilter{Query: "война"})
	book, err := st.GetBook(ctx, page.Items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if book.SeriesID == 0 || len(book.AuthorRefs) != 1 || book.AuthorRefs[0].ID == 0 {
		t.Errorf("book links = series %d, authors %+v", book.SeriesID, book.AuthorRefs)
	}
}

func TestBackfillYears(t *testing.T) {
	st, _ := seed(t)
	ctx := context.Background()

	if _, err := st.db.ExecContext(ctx, `UPDATE books SET year = '22011' WHERE rel_path = 'war.fb2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE books SET year = '2004-2005' WHERE rel_path = 'anna.fb2'`); err != nil {
		t.Fatal(err)
	}

	n, err := st.BackfillYears(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("backfilled %d rows, want 2", n)
	}

	var war, anna string
	st.db.QueryRowContext(ctx, `SELECT year FROM books WHERE rel_path = 'war.fb2'`).Scan(&war)
	st.db.QueryRowContext(ctx, `SELECT year FROM books WHERE rel_path = 'anna.fb2'`).Scan(&anna)
	if war != "" || anna != "2004" {
		t.Errorf("years = %q, %q; want \"\", \"2004\"", war, anna)
	}
}

func TestListBooksMissingHidden(t *testing.T) {
	st, root := seed(t)
	ctx := context.Background()

	if _, err := st.db.ExecContext(ctx,
		`UPDATE books SET missing = 1 WHERE root_id = ? AND rel_path = 'anna.fb2'`, root.ID); err != nil {
		t.Fatal(err)
	}

	page, _ := st.ListBooks(ctx, BookFilter{})
	if page.Total != 2 {
		t.Errorf("total with missing hidden = %d, want 2", page.Total)
	}

	page, _ = st.ListBooks(ctx, BookFilter{IncludeMissing: true})
	if page.Total != 3 {
		t.Errorf("total with missing shown = %d, want 3", page.Total)
	}
}

func ptr[T any](v T) *T { return &v }
