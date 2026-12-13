-- Missing files: a book that was not seen during the last scan of its root.
-- Kept instead of being deleted, so a moved/renamed file can be reported and a
-- rescan can restore the row.
ALTER TABLE books ADD COLUMN missing INTEGER NOT NULL DEFAULT 0;

CREATE INDEX books_missing_idx ON books (root_id) WHERE missing = 1;
