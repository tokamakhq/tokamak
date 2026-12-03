-- 000002: which backend owns the platform capture objects (Tokamak Lite).
--
-- Capture rows record the "platform" provider, not which backend received the
-- object, and the platform store can be an S3 bucket (ARCHIVE_S3_*) or, on a
-- single-host Lite deployment, local disk (CAPTURE_LOCAL_STORAGE_PATH). This
-- single row records which of the two the platform objects were written to:
-- core claims it atomically at startup, before the platform store serves
-- anything ('s3' when platform object references already exist, since the
-- platform store was S3-only before Tokamak Lite; the configured backend on a
-- fresh install), and refuses to start a platform store of the other kind,
-- so a configuration change can never point
-- existing records, sessions, exports and blocks at a store that never held
-- them. Moving the objects is an operator step, documented in
-- docs/reference/data-capture.md (Storage layout): stop every core instance
-- and let it drain, keeping all of them stopped (the owner is checked when a
-- store starts, so it does not fence a running core); make the final copy of
-- every platform object to the new backend under the same keys; verify the
-- copy; record the new owner with an upsert keyed by the singleton id (an
-- upgraded database whose S3 owner was only inferred from existing platform
-- rows has no row yet, so a plain UPDATE would change nothing), e.g.
--   INSERT INTO capture_platform_backend (id, backend) VALUES (1, 's3')
--     ON CONFLICT (id) DO UPDATE SET backend = EXCLUDED.backend, recorded_at = now();
-- verify it (SELECT backend FROM capture_platform_backend: one row, the new
-- owner); change the configuration; and only then start core again.
--
-- Locks (R6): the table is new and nothing references it; the bound only
-- keeps a boot from waiting should anything hold a schema lock. Every
-- statement is idempotent, so a failed boot simply reruns it.
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS {{SCHEMA}}.capture_platform_backend (
    id smallint PRIMARY KEY DEFAULT 1,
    backend text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_capture_platform_backend_single_row CHECK (id = 1),
    CONSTRAINT ck_capture_platform_backend_backend CHECK (backend = ANY (ARRAY['s3'::text, 'local'::text]))
);
