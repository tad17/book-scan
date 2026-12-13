-- Partial indexes for the catalog. The books table is wide (annotations), so a
-- full scan reads hundreds of MB. These indexes let the planner sort and
-- group using narrow structures for the common "status = 0 AND missing = 0"
-- filter.
CREATE INDEX books_title_part_idx
  ON books (title COLLATE NOCASE, id)
  WHERE status = 0 AND missing = 0;

CREATE INDEX books_lang_part_idx
  ON books (lang)
  WHERE status = 0 AND missing = 0;

CREATE INDEX books_size_part_idx
  ON books (size DESC, id DESC)
  WHERE status = 0 AND missing = 0;

CREATE INDEX books_year_part_idx
  ON books (CAST(coalesce(nullif(year, ''), '0') AS INTEGER) DESC, id DESC)
  WHERE status = 0 AND missing = 0;
