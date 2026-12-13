-- One current issue per file, not a growing log of duplicates. Older rows are
-- collapsed before the unique index is created.
DELETE FROM scan_issues
WHERE id NOT IN (SELECT max(id) FROM scan_issues GROUP BY root_id, rel_path);

CREATE UNIQUE INDEX scan_issues_path_idx ON scan_issues (root_id, rel_path);
