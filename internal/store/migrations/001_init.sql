-- Initial schema. One migration per integer prefix; PRAGMA user_version tracks
-- the applied version.

CREATE TABLE roots (
  id         INTEGER PRIMARY KEY,
  path       TEXT    NOT NULL UNIQUE,
  enabled    INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);

CREATE TABLE series (
  id    INTEGER PRIMARY KEY,
  title TEXT NOT NULL UNIQUE
);

CREATE TABLE books (
  id              INTEGER PRIMARY KEY,
  root_id         INTEGER NOT NULL REFERENCES roots(id) ON DELETE CASCADE,
  rel_path        TEXT    NOT NULL,
  size            INTEGER NOT NULL DEFAULT 0,
  mtime_ns        INTEGER NOT NULL DEFAULT 0,
  content_hash    TEXT,
  title           TEXT    NOT NULL DEFAULT '',
  lang            TEXT,
  year            TEXT,
  publisher       TEXT,
  isbn            TEXT,
  document_id     TEXT,
  series_id       INTEGER REFERENCES series(id) ON DELETE SET NULL,
  series_no       TEXT,
  series_sort     REAL,
  annotation      TEXT,
  annotation_text TEXT,
  cover_binary_id TEXT,
  cover_state     INTEGER NOT NULL DEFAULT 0,
  status          INTEGER NOT NULL DEFAULT 0,
  error           TEXT,
  first_seen_at   INTEGER NOT NULL DEFAULT (unixepoch()),
  last_seen_at    INTEGER NOT NULL DEFAULT (unixepoch()),
  last_scan_id    INTEGER,
  UNIQUE (root_id, rel_path)
);

CREATE INDEX books_series_idx ON books (series_id, series_sort);
CREATE INDEX books_year_idx   ON books (year);
CREATE INDEX books_hash_idx   ON books (content_hash) WHERE content_hash IS NOT NULL;
CREATE INDEX books_title_idx  ON books (title COLLATE NOCASE);
CREATE INDEX books_scan_idx   ON books (last_scan_id);

CREATE TABLE authors (
  id           INTEGER PRIMARY KEY,
  norm         TEXT NOT NULL UNIQUE,
  sort_name    TEXT NOT NULL,
  display_name TEXT NOT NULL
);

CREATE TABLE book_authors (
  book_id   INTEGER NOT NULL REFERENCES books(id) ON DELETE CASCADE,
  author_id INTEGER NOT NULL REFERENCES authors(id) ON DELETE CASCADE,
  ord       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (book_id, author_id)
);

CREATE INDEX book_authors_author_idx ON book_authors (author_id);

CREATE TABLE genres (
  id    INTEGER PRIMARY KEY,
  code  TEXT NOT NULL UNIQUE,
  title TEXT
);

CREATE TABLE book_genres (
  book_id  INTEGER NOT NULL REFERENCES books(id) ON DELETE CASCADE,
  genre_id INTEGER NOT NULL REFERENCES genres(id) ON DELETE CASCADE,
  PRIMARY KEY (book_id, genre_id)
);

CREATE INDEX book_genres_genre_idx ON book_genres (genre_id);

CREATE TABLE scans (
  id            INTEGER PRIMARY KEY,
  root_id       INTEGER REFERENCES roots(id) ON DELETE SET NULL,
  mode          TEXT    NOT NULL DEFAULT 'incremental',
  state         TEXT    NOT NULL DEFAULT 'running',
  started_at    INTEGER NOT NULL DEFAULT (unixepoch()),
  finished_at   INTEGER,
  files_seen    INTEGER NOT NULL DEFAULT 0,
  files_new     INTEGER NOT NULL DEFAULT 0,
  files_updated INTEGER NOT NULL DEFAULT 0,
  files_skipped INTEGER NOT NULL DEFAULT 0,
  files_failed  INTEGER NOT NULL DEFAULT 0,
  message       TEXT
);

CREATE TABLE scan_issues (
  id         INTEGER PRIMARY KEY,
  scan_id    INTEGER REFERENCES scans(id) ON DELETE CASCADE,
  root_id    INTEGER REFERENCES roots(id) ON DELETE CASCADE,
  rel_path   TEXT    NOT NULL,
  kind       TEXT    NOT NULL,
  message    TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);

CREATE INDEX scan_issues_scan_idx ON scan_issues (scan_id);

-- FTS5 index. `rowid` equals books.id; it is maintained explicitly inside the
-- same transactions that write books (no external-content triggers).
CREATE VIRTUAL TABLE books_fts USING fts5 (
  title,
  authors,
  annotation,
  tokenize = 'unicode61 remove_diacritics 2',
  prefix = '2 3'
);
