-- Schema v3: indexes for the web dashboard's per-worker views (DIST.md section 17).
--
-- jobs_worker_hist serves "this worker's jobs, newest first" with keyset pagination
-- (WHERE worker_id = ? AND (submitted_at, id) < (?, ?) ORDER BY submitted_at DESC, id DESC): one index
-- range scan, no sort. jobs_worker_status serves the lifetime totals per worker and outcome
-- (GROUP BY worker_id, status) and the status-filtered count, from the index alone.
CREATE INDEX jobs_worker_hist ON jobs (worker_id, submitted_at DESC, id DESC);
CREATE INDEX jobs_worker_status ON jobs (worker_id, status);
