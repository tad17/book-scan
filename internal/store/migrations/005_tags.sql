-- Tags: many-to-many, with provenance so that AI-generated tags can coexist
-- with manual ones and be weighted/filtered later.
CREATE TABLE tags (
  id         INTEGER PRIMARY KEY,
  name       TEXT NOT NULL,
  name_key   TEXT NOT NULL UNIQUE,
  kind       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);

CREATE TABLE book_tags (
  book_id    INTEGER NOT NULL REFERENCES books(id) ON DELETE CASCADE,
  tag_id     INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
  source     TEXT    NOT NULL DEFAULT 'manual', -- manual | ai | import
  confidence REAL,                              -- 0..1, for AI tags
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  PRIMARY KEY (book_id, tag_id)
);

CREATE INDEX book_tags_tag_idx ON book_tags (tag_id);

-- Free-form JSON for a future AI enrichment pipeline (summary, mood, quality
-- score, ...). Kept separate from the fields the scanner owns.
ALTER TABLE books ADD COLUMN ai_data TEXT;
