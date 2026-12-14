CREATE TABLE IF NOT EXISTS docreview_migrations (
    id text PRIMARY KEY,
    provider text NOT NULL,
    created_at timestamptz NOT NULL,
    document jsonb NOT NULL
);

CREATE INDEX IF NOT EXISTS docreview_migrations_provider
    ON docreview_migrations (provider, created_at, id);

CREATE INDEX IF NOT EXISTS docreview_migrations_created
    ON docreview_migrations (created_at, id);

ALTER TABLE docreview_migrations
    ADD COLUMN IF NOT EXISTS updated_at timestamptz NOT NULL DEFAULT now();

CREATE INDEX IF NOT EXISTS docreview_migrations_updated
    ON docreview_migrations (updated_at, id);

-- An empty job name denotes a retirement evaluation.
CREATE TABLE IF NOT EXISTS docreview_work (
    migration_id text NOT NULL REFERENCES docreview_migrations(id) ON DELETE CASCADE,
    job_name text NOT NULL,
    available_at timestamptz NOT NULL,
    lease_token text,
    lease_until timestamptz,
    lease_generation bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (migration_id, job_name),
    CHECK ((lease_token IS NULL) = (lease_until IS NULL))
);

CREATE INDEX IF NOT EXISTS docreview_work_due
    ON docreview_work (available_at, migration_id, job_name);

CREATE TABLE IF NOT EXISTS docreview_downstreams (
    repo text NOT NULL,
    migration_id text NOT NULL REFERENCES docreview_migrations(id) ON DELETE CASCADE,
    PRIMARY KEY (repo, migration_id)
);
