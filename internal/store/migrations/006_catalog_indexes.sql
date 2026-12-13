-- Query-planner support for the catalog. Without these, counting and faceting
-- 98k books falls back to full table scans.
CREATE INDEX books_status_idx ON books (status, missing);
CREATE INDEX books_lang_idx ON books (lang) WHERE lang <> '';
CREATE INDEX books_size_idx ON books (size DESC);
