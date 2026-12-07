-- A regression is one submission: a set of tests, each run with a range of
-- seeds.
CREATE TABLE regressions (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name         TEXT        NOT NULL,
    priority     TEXT        NOT NULL CHECK (priority IN ('premerge', 'nightly')),
    -- 0 means every test uses its own budget from the manifest.
    cycle_budget BIGINT      NOT NULL CHECK (cycle_budget >= 0),
    -- Fault injection settings; NULL means none.
    faults       JSONB,
    job_count    INTEGER     NOT NULL CHECK (job_count > 0),
    submitted_at TIMESTAMPTZ NOT NULL
);

-- A job is one test with one seed. It moves queued -> leased -> done, and
-- back from leased to queued if its lease expires.
CREATE TABLE jobs (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    regression_id BIGINT      NOT NULL REFERENCES regressions (id) ON DELETE CASCADE,
    test          TEXT        NOT NULL,
    seed          BIGINT      NOT NULL CHECK (seed >= 0),
    state         TEXT        NOT NULL CHECK (state IN ('queued', 'leased', 'done')),
    queued_at     TIMESTAMPTZ NOT NULL,
    -- Leases granted so far.
    attempts      INTEGER     NOT NULL DEFAULT 0,

    -- The current lease, set exactly while state = 'leased'. worker_id stays
    -- set after the job is done, naming the worker that produced the result.
    lease_token      TEXT        NOT NULL DEFAULT '',
    lease_expires_at TIMESTAMPTZ,
    worker_id        TEXT        NOT NULL DEFAULT '',

    -- The verdict, set exactly when state = 'done'.
    status          TEXT        NOT NULL DEFAULT '' CHECK (status IN ('', 'pass', 'fail', 'error')),
    failure_kind    TEXT        NOT NULL DEFAULT '',
    failure_message TEXT        NOT NULL DEFAULT '',
    finished_at     TIMESTAMPTZ,

    UNIQUE (regression_id, test, seed),
    CHECK ((state = 'leased') = (lease_token <> '')),
    CHECK ((state = 'leased') = (lease_expires_at IS NOT NULL)),
    CHECK ((state = 'done') = (status <> '')),
    CHECK ((state = 'done') = (finished_at IS NOT NULL))
);

-- Workers take the queued job with the lowest id.
CREATE INDEX jobs_queued ON jobs (id) WHERE state = 'queued';
-- The coordinator looks for leases that have run out.
CREATE INDEX jobs_leased ON jobs (lease_expires_at) WHERE state = 'leased';
CREATE INDEX jobs_by_regression ON jobs (regression_id);

-- An attempt is one lease on a job. It ends as 'completed', with the result
-- the worker reported, or as 'expired' if the worker went silent.
CREATE TABLE attempts (
    job_id      BIGINT      NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    number      INTEGER     NOT NULL CHECK (number >= 1),
    worker_id   TEXT        NOT NULL,
    lease_token TEXT        NOT NULL UNIQUE,
    leased_at   TIMESTAMPTZ NOT NULL,
    ended_at    TIMESTAMPTZ,
    outcome     TEXT        NOT NULL CHECK (outcome IN ('running', 'completed', 'expired')),

    -- The result the worker reported, set when outcome = 'completed'.
    status             TEXT             NOT NULL DEFAULT '' CHECK (status IN ('', 'pass', 'fail', 'error')),
    failure_kind       TEXT             NOT NULL DEFAULT '',
    failure_message    TEXT             NOT NULL DEFAULT '',
    exit_code          INTEGER          NOT NULL DEFAULT 0,
    signal             TEXT             NOT NULL DEFAULT '',
    cycles             BIGINT           NOT NULL DEFAULT 0,
    wall_seconds       DOUBLE PRECISION NOT NULL DEFAULT 0,
    model_fingerprint  TEXT             NOT NULL DEFAULT '',
    model_reused       BOOLEAN          NOT NULL DEFAULT FALSE,
    build_seconds      DOUBLE PRECISION NOT NULL DEFAULT 0,
    build_wait_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    -- Compile runs that failed and were retried while building the model for
    -- this attempt. Summed per regression, so retries are visible.
    build_retries      INTEGER          NOT NULL DEFAULT 0 CHECK (build_retries >= 0),
    fault_class        TEXT             NOT NULL DEFAULT '',
    fault_kind         TEXT             NOT NULL DEFAULT '',
    fault_fired        BOOLEAN          NOT NULL DEFAULT FALSE,
    -- SHA-256 of the log; the log itself is a file in the log store.
    log_hash           TEXT             NOT NULL DEFAULT '',

    PRIMARY KEY (job_id, number),
    CHECK ((outcome = 'running') = (ended_at IS NULL)),
    CHECK ((outcome = 'completed') = (status <> ''))
);

-- A job has at most one accepted result and at most one live lease. The
-- coordinator's code already ensures both; these indexes make the database
-- refuse a second one even if that code is wrong.
CREATE UNIQUE INDEX attempts_one_result_per_job ON attempts (job_id) WHERE outcome = 'completed';
CREATE UNIQUE INDEX attempts_one_live_lease_per_job ON attempts (job_id) WHERE outcome = 'running';
