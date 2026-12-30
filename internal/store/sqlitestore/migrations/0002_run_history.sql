-- Schema v2: run_history, one row per SUCCEEDED attempt, for runtime estimation and for checking
-- the estimates afterwards (DIST.md section 15).
--
-- active_ms is the guest's run time without queue time, staging, upload and paused time. features is
-- the serialized gpurun.v1.EtaFeatures the job was submitted with (sizes, counts and hashes only).
-- prior_* is the estimate made when the run started (0 = none was made), live_* the predicted TOTAL
-- active runtime when the run was 25/50/75 % done (NULL = not reached or no progress reporting).
-- Times are unix nanoseconds. No foreign key to jobs: history outlives job retention; it is pruned
-- to the newest N runs per package instead.

CREATE TABLE run_history (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id         TEXT    NOT NULL,
    attempt        INTEGER NOT NULL,
    package_name   TEXT    NOT NULL,
    package_digest TEXT    NOT NULL DEFAULT '',
    wasm_sha256    TEXT    NOT NULL DEFAULT '',
    worker_class   TEXT    NOT NULL DEFAULT '',
    worker_name    TEXT    NOT NULL DEFAULT '',
    features       BLOB    NOT NULL,
    input_bytes    INTEGER NOT NULL DEFAULT 0,
    active_ms      INTEGER NOT NULL,
    outcome        TEXT    NOT NULL DEFAULT 'succeeded',
    started_at     INTEGER NOT NULL DEFAULT 0,
    finished_at    INTEGER NOT NULL,
    prior_p50_ms   INTEGER NOT NULL DEFAULT 0,
    prior_p80_ms   INTEGER NOT NULL DEFAULT 0,
    prior_basis    TEXT    NOT NULL DEFAULT '',
    prior_n        INTEGER NOT NULL DEFAULT 0,
    live25_ms      INTEGER,
    live50_ms      INTEGER,
    live75_ms      INTEGER
);
CREATE UNIQUE INDEX run_history_job ON run_history (job_id, attempt);
CREATE INDEX run_history_pkg ON run_history (package_name, finished_at DESC, id DESC);
