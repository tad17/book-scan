-- Heartbeat for scans. A row in state 'running' is only trusted while its
-- heartbeat is fresh: a CLI scan and the server can share one database, and a
-- crashed process must not leave a perpetual progress bar.
ALTER TABLE scans ADD COLUMN heartbeat_at INTEGER;

UPDATE scans SET heartbeat_at = coalesce(finished_at, started_at);
