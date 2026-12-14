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

CREATE TABLE IF NOT EXISTS docreview_evidence_budget (
    singleton boolean PRIMARY KEY CHECK (singleton),
    bytes bigint NOT NULL CHECK (bytes >= 0)
);

CREATE OR REPLACE FUNCTION docreview_evidence_bytes(snapshot jsonb) RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT coalesce((SELECT sum(coalesce(octet_length(job->>'patch'), 0)::bigint +
                                    coalesce(octet_length(job->>'report'), 0))
                     FROM jsonb_array_elements(coalesce(nullif(snapshot->'jobs', 'null'::jsonb), '[]'::jsonb)) AS job), 0)::bigint
           + coalesce(octet_length(snapshot #>> '{retirement,last_report}'), 0)
$$;

LOCK TABLE docreview_migrations IN SHARE ROW EXCLUSIVE MODE;
INSERT INTO docreview_evidence_budget (singleton, bytes)
SELECT true, coalesce(sum(docreview_evidence_bytes(document)), 0)::bigint
FROM docreview_migrations
HAVING NOT EXISTS (SELECT 1 FROM docreview_evidence_budget)
ON CONFLICT (singleton) DO NOTHING;

CREATE OR REPLACE FUNCTION docreview_charge_evidence() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE
    delta bigint := 0;
    updated bigint;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        delta := delta - docreview_evidence_bytes(OLD.document);
    END IF;
    IF TG_OP <> 'DELETE' THEN
        delta := delta + docreview_evidence_bytes(NEW.document);
    END IF;
    IF delta <> 0 THEN
        UPDATE docreview_evidence_budget SET bytes = bytes + delta
        WHERE singleton AND (delta < 0 OR bytes + delta <= 4294967296);
        GET DIAGNOSTICS updated = ROW_COUNT;
        IF updated = 0 THEN
            RAISE EXCEPTION USING ERRCODE = 'P5401', MESSAGE = 'migration evidence storage quota exceeded';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE TRIGGER docreview_evidence_budget_trigger
AFTER INSERT OR UPDATE OF document OR DELETE ON docreview_migrations
FOR EACH ROW EXECUTE FUNCTION docreview_charge_evidence();
