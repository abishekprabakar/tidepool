-- Per-regression cache settings.
ALTER TABLE regressions
    -- TRUE: the regression's jobs neither read nor write the result cache.
    ADD COLUMN no_cache            BOOLEAN          NOT NULL DEFAULT FALSE,
    -- The share of cache hits that are run again to check the stored result.
    ADD COLUMN cache_audit_percent DOUBLE PRECISION NOT NULL DEFAULT 0
        CHECK (cache_audit_percent >= 0 AND cache_audit_percent <= 100);

-- What the cache did for each attempt.
ALTER TABLE attempts
    -- The cycle budget the run used, and a hash of what the testbench
    -- printed. The audit compares both with the stored result.
    ADD COLUMN cycle_budget     BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN output_hash      TEXT    NOT NULL DEFAULT '',
    -- hit: the stored result was used and nothing ran.
    -- miss: nothing was stored under the key, so the job ran.
    -- audit: a result was stored, and the job ran anyway to check it.
    -- bypass: the cache was not consulted.
    ADD COLUMN cache_outcome    TEXT    NOT NULL DEFAULT ''
        CHECK (cache_outcome IN ('', 'hit', 'miss', 'audit', 'bypass')),
    ADD COLUMN cache_key        TEXT    NOT NULL DEFAULT '',
    -- Everything the key was computed from, kept so a hit or a miss can be
    -- explained afterwards.
    ADD COLUMN cache_inputs     JSONB,
    ADD COLUMN cache_checked_at TIMESTAMPTZ,
    -- TRUE if this attempt's result was written to the cache.
    ADD COLUMN cache_stored     BOOLEAN NOT NULL DEFAULT FALSE,
    -- How an audit re-run compared with the stored result.
    ADD COLUMN audit_outcome    TEXT    NOT NULL DEFAULT ''
        CHECK (audit_outcome IN ('', 'match', 'mismatch', 'inconclusive')),
    ADD COLUMN audit_detail     TEXT    NOT NULL DEFAULT '',
    ADD CHECK (audit_outcome = '' OR cache_outcome = 'audit'),
    ADD CHECK (NOT cache_stored OR cache_outcome = 'miss');

-- A cache entry is the stored result of one job, filed under the hash of
-- everything that result depends on.
CREATE TABLE cache_entries (
    cache_key TEXT PRIMARY KEY CHECK (length(cache_key) = 64),
    -- valid: lookups may return it.
    -- quarantined: the result under this key was found not to be
    -- reproducible. It is never returned, and nothing new is stored under
    -- the key.
    state     TEXT NOT NULL CHECK (state IN ('valid', 'quarantined')),

    -- The stored result. A quarantined row may be an empty marker.
    status       TEXT             NOT NULL DEFAULT '',
    cycles       BIGINT           NOT NULL DEFAULT 0,
    wall_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    output_hash  TEXT             NOT NULL DEFAULT '',
    log_hash     TEXT             NOT NULL DEFAULT '',
    fault_class  TEXT             NOT NULL DEFAULT '',
    fault_kind   TEXT             NOT NULL DEFAULT '',
    fault_fired  BOOLEAN          NOT NULL DEFAULT FALSE,

    -- What the key was computed from, and where the result came from.
    inputs        JSONB,
    source_job_id BIGINT REFERENCES jobs (id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL,

    quarantined_at    TIMESTAMPTZ,
    quarantine_reason TEXT NOT NULL DEFAULT '',

    -- Only passing results are served from the cache. A failure or an error
    -- is never stored; the coordinator's code decides that, and this
    -- constraint makes the database refuse it even if that code is wrong.
    CHECK (state = 'quarantined' OR status = 'pass'),
    CHECK ((state = 'quarantined') = (quarantined_at IS NOT NULL))
);
