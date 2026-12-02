CREATE TABLE IF NOT EXISTS jobs (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    subject text NOT NULL,
    action text NOT NULL,
    resource text NOT NULL,
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'succeeded', 'failed')),
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    lease_until timestamptz,
    allowed boolean NOT NULL DEFAULT false,
    reason text NOT NULL DEFAULT '',
    replica text NOT NULL DEFAULT '',
    error text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS jobs_active_idx ON jobs (id) WHERE status IN ('queued', 'running');
