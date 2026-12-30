-- Schema v1: jobs, events, job_blobs (blob references of live jobs), blob_use (blob GC clock).
--
-- jobs.spec / jobs.info hold serialized protobuf (gpurun.v1.JobSpec / gpurun.v1.JobInfo without its
-- spec). The scalar columns duplicate fields of those messages for indexing; the blobs are the
-- source of truth and both are always written together.
-- Times are unix nanoseconds (INTEGER). status is the pb.JobStatus number (QUEUED = 1,
-- SUCCEEDED/FAILED/CANCELED = 6/7/8).

CREATE TABLE jobs (
    id           TEXT PRIMARY KEY,
    status       INTEGER NOT NULL,
    priority     INTEGER NOT NULL DEFAULT 0,
    submitted_at INTEGER NOT NULL,
    finished_at  INTEGER,
    worker_id    TEXT    NOT NULL DEFAULT '',
    worker_name  TEXT    NOT NULL DEFAULT '',
    attempt      INTEGER NOT NULL DEFAULT 0,
    offered      INTEGER NOT NULL DEFAULT 0,
    lost         INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL DEFAULT 0,
    cancel_req   INTEGER NOT NULL DEFAULT 0,
    name         TEXT    NOT NULL DEFAULT '',
    spec         BLOB    NOT NULL,
    info         BLOB    NOT NULL
);

-- The persistent queue: QUEUED jobs in scheduling order (priority desc, FIFO, id).
CREATE INDEX jobs_queue ON jobs (priority DESC, submitted_at, id) WHERE status = 1;
CREATE INDEX jobs_status ON jobs (status, submitted_at);
CREATE INDEX jobs_submitted ON jobs (submitted_at DESC, id DESC);
CREATE INDEX jobs_finished ON jobs (finished_at) WHERE finished_at IS NOT NULL;
CREATE INDEX jobs_worker ON jobs (worker_id) WHERE worker_id <> '';

-- Per-job event log; seq is gapless from 1 per job. No foreign key to jobs on purpose: the server
-- appends the first event ("submitted") before the job row is committed, and the store deletes a
-- job's events itself in the same transaction as the job.
CREATE TABLE events (
    job_id  TEXT    NOT NULL,
    seq     INTEGER NOT NULL,
    attempt INTEGER NOT NULL,
    json    BLOB    NOT NULL,
    PRIMARY KEY (job_id, seq)
) WITHOUT ROWID;

-- Blob digests a job references: kind 0 = package/input (written once), 1 = output.
CREATE TABLE job_blobs (
    job_id TEXT    NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    digest TEXT    NOT NULL,
    kind   INTEGER NOT NULL,
    PRIMARY KEY (job_id, digest, kind)
) WITHOUT ROWID;
CREATE INDEX job_blobs_digest ON job_blobs (digest);

-- Last time the server used a blob (the 7-day unreferenced-blob GC clock).
CREATE TABLE blob_use (
    digest    TEXT PRIMARY KEY,
    last_used INTEGER NOT NULL
) WITHOUT ROWID;
