-- Quarantine journal. Files are moved, never deleted; every move can be
-- restored from the /quarantine page.
CREATE TABLE quarantine (
  id              INTEGER PRIMARY KEY,
  batch_id        TEXT    NOT NULL,
  book_id         INTEGER NOT NULL,
  hash            TEXT    NOT NULL,
  size            INTEGER NOT NULL,
  original_path   TEXT    NOT NULL,
  quarantine_path TEXT    NOT NULL,
  state           TEXT    NOT NULL DEFAULT 'stored', -- stored | restored
  created_at      INTEGER NOT NULL DEFAULT (unixepoch()),
  restored_at     INTEGER
);

CREATE INDEX quarantine_batch_idx ON quarantine (batch_id);
CREATE INDEX quarantine_book_idx ON quarantine (book_id);
