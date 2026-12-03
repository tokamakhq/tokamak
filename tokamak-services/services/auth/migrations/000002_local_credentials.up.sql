-- 000002: local password credentials (Tokamak Lite).
--
-- A deployment whose auth service runs with
-- TOKAMAK_AUTH_PASSWORD_DIRECTORY=local (config key PASSWORD_DIRECTORY) signs
-- people in with an email and password that Tokamak verifies itself, instead
-- of asking Keycloak. One row per user that has such a password; the account
-- itself is the ordinary users row, so memberships, RBAC, API keys and
-- sessions are unchanged. Deployments that use Keycloak never write this
-- table.
--
-- Only an argon2id PHC string is stored, never the password. failed_attempts
-- and locked_until carry the per-account lockout that Keycloak's brute-force
-- protection provides elsewhere.
--
-- local_bootstrap tracks the installer's one-time first-administrator
-- bootstrap (auth-local-user bootstrap-admin). It holds at most one row. The
-- row is written as 'pending', bound to the account's user_id and to a
-- fingerprint of the credential bootstrap provisioned (sha256 of the stored
-- PHC string, never the password), in the same transaction that provisions
-- that credential; an interrupted run is resumed only for that address, user
-- and credential. It becomes 'complete' only after approval and the platform
-- Owner grant succeeded; once complete, bootstrap never runs again, even if
-- every local account is later removed. user_id carries no foreign key on
-- purpose: removing the account must neither be blocked by nor erase the
-- record that bootstrap already happened.
--
-- Locks (R6): both tables are new, but the foreign key from local_credentials
-- to the EXISTING users table takes a SHARE ROW EXCLUSIVE lock on users,
-- which conflicts with user writes. Auth migrates at boot on every deployment,
-- including Keycloak ones, so the wait is bounded: a busy users table makes
-- this migration fail fast and the transaction roll back, and the next boot
-- reruns it (every statement is idempotent).
SET LOCAL lock_timeout = '5s';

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

COMMENT ON TABLE {{SCHEMA}}.local_credentials IS 'Tokamak-verified passwords (TOKAMAK_AUTH_PASSWORD_DIRECTORY=local, Tokamak Lite). argon2id PHC strings only; never written when Keycloak is the directory.';

CREATE TABLE IF NOT EXISTS {{SCHEMA}}.local_bootstrap (
    id smallint PRIMARY KEY CHECK (id = 1),
    email text NOT NULL,
    user_id bigint NOT NULL,
    credential_fingerprint text NOT NULL,
    state text NOT NULL CHECK (state IN ('pending', 'complete')),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    CONSTRAINT ck_local_bootstrap_completed CHECK ((state = 'complete') = (completed_at IS NOT NULL))
);

COMMENT ON TABLE {{SCHEMA}}.local_bootstrap IS 'State of the Tokamak Lite first-administrator bootstrap (auth-local-user bootstrap-admin). At most one row: pending (bound to user_id and the provisioned credential fingerprint, resumable only for that address) or complete (bootstrap is a permanent no-op).';

-- local_install binds this database to the Tokamak Lite installation that
-- first claimed it: the fingerprint of the launcher's keyring (the secrets
-- it generated). At most one row, written once (INSERT ... ON CONFLICT DO
-- NOTHING by auth-local-user claim-keyring); a launcher whose keyring does
-- not match learns that the database belongs to another installation
-- instead of treating it as fresh. Only a fingerprint is stored, never a
-- secret.
CREATE TABLE IF NOT EXISTS {{SCHEMA}}.local_install (
    id smallint PRIMARY KEY CHECK (id = 1),
    keyring_fingerprint text NOT NULL,
    claimed_at timestamp with time zone DEFAULT now() NOT NULL
);

COMMENT ON TABLE {{SCHEMA}}.local_install IS 'Tokamak Lite installation claim: the keyring fingerprint of the launcher that first initialized this database. At most one row, never overwritten.';
