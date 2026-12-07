-- Reruns of failing jobs (flaky detection), queue order by priority with
-- aging, and failure signatures.

-- How many times a failing job of this regression is run again. It is fixed
-- when the regression is submitted, so a later change to the coordinator's
-- setting does not change the rules for a regression that is under way.
ALTER TABLE regressions
    ADD COLUMN max_reruns INTEGER NOT NULL DEFAULT 0 CHECK (max_reruns >= 0);

ALTER TABLE jobs
    -- The job's place in the queue: workers take the queued job with the
    -- earliest rank_at. It is the time the job was queued, plus a delay for
    -- nightly jobs. A premerge job therefore goes ahead of every nightly job
    -- that was queued less than that delay before it, and a nightly job that
    -- has waited longer than the delay goes ahead of new premerge jobs. That
    -- is the aging: waiting improves a job's place, without any row ever
    -- being updated.
    ADD COLUMN rank_at           TIMESTAMPTZ,
    -- Runs of the job that have a result so far. A job normally has one; a
    -- failing job is run again and has up to 1 + max_reruns.
    ADD COLUMN runs              INTEGER NOT NULL DEFAULT 0 CHECK (runs >= 0),
    -- Leases on the job that expired. A job is given up when this reaches
    -- the coordinator's limit.
    ADD COLUMN expired_leases    INTEGER NOT NULL DEFAULT 0 CHECK (expired_leases >= 0),
    -- TRUE if the verdict came from the result cache and nothing was run.
    ADD COLUMN from_cache        BOOLEAN NOT NULL DEFAULT FALSE,
    -- Identifies the cause of the failure, for grouping; see failure_signatures.
    ADD COLUMN failure_signature TEXT    NOT NULL DEFAULT '';

-- Rows from before this migration.
UPDATE jobs SET
    rank_at        = queued_at,
    runs           = (SELECT COUNT(*) FROM attempts WHERE attempts.job_id = jobs.id AND attempts.outcome = 'completed'),
    expired_leases = (SELECT COUNT(*) FROM attempts WHERE attempts.job_id = jobs.id AND attempts.outcome = 'expired'),
    from_cache     = EXISTS (SELECT 1 FROM attempts WHERE attempts.job_id = jobs.id AND attempts.cache_outcome = 'hit');
ALTER TABLE jobs ALTER COLUMN rank_at SET NOT NULL;

-- A job's verdict can now also be 'flaky': its runs disagreed.
ALTER TABLE jobs DROP CONSTRAINT jobs_status_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_status_check
    CHECK (status IN ('', 'pass', 'fail', 'error', 'flaky'));

DROP INDEX jobs_queued;
CREATE INDEX jobs_queued ON jobs (rank_at, id) WHERE state = 'queued';
-- For per-test statistics.
CREATE INDEX jobs_by_test ON jobs (test);

ALTER TABLE attempts
    -- Which run of the job this lease is for: 1 for the first run, 2 and up
    -- for reruns after a failure. A lease that expires is retried with the
    -- same run number.
    ADD COLUMN run               INTEGER NOT NULL DEFAULT 1 CHECK (run >= 1),
    ADD COLUMN failure_signature TEXT    NOT NULL DEFAULT '';

-- A job used to have at most one result. Now each run of a job has at most
-- one: the guarantee that nothing is counted twice, restated per run.
DROP INDEX attempts_one_result_per_job;
CREATE UNIQUE INDEX attempts_one_result_per_run ON attempts (job_id, run) WHERE outcome = 'completed';

-- One row per distinct failure cause ever seen. The signature is a hash of
-- the failure kind and the normalized message (internal/triage).
CREATE TABLE failure_signatures (
    signature          TEXT PRIMARY KEY,
    failure_kind       TEXT        NOT NULL,
    normalized_message TEXT        NOT NULL,
    first_seen_at      TIMESTAMPTZ NOT NULL
);
