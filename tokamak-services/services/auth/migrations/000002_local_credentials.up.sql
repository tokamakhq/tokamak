-- 000002: local password credentials (Tokamak Lite).
--
-- A deployment that runs with TOKAMAK_AUTH_DIRECTORY=local signs people in
-- with an email and password that Tokamak verifies itself, instead of asking
-- Keycloak. One row per user that has such a password; the account itself is
-- the ordinary users row, so memberships, RBAC, API keys and sessions are
-- unchanged. Deployments that use Keycloak never write this table.
--
-- Only an argon2id PHC string is stored, never the password. failed_attempts
-- and locked_until carry the per-account lockout that Keycloak's brute-force
-- protection provides elsewhere.
--
-- New, empty table: no lock_timeout is needed and the statements are
-- idempotent so a failed boot simply reruns them.
CREATE TABLE IF NOT EXISTS {{SCHEMA}}.local_credentials (
    user_id bigint PRIMARY KEY REFERENCES {{SCHEMA}}.users (id) ON DELETE CASCADE,
    password_hash text NOT NULL,
    failed_attempts integer DEFAULT 0 NOT NULL,
    locked_until timestamp with time zone,
    password_changed_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_local_credentials_hash CHECK (password_hash LIKE '$argon2id$%'),
    CONSTRAINT ck_local_credentials_failed_attempts CHECK (failed_attempts >= 0)
);

COMMENT ON TABLE {{SCHEMA}}.local_credentials IS 'Tokamak-verified passwords (TOKAMAK_AUTH_DIRECTORY=local, Tokamak Lite). argon2id PHC strings only; never written when Keycloak is the directory.';
