-- 000002 down: remove local password credentials, the bootstrap record and
-- the installation claim.
--
-- DESTRUCTIVE: every local password is lost; the users themselves remain.
DROP TABLE IF EXISTS {{SCHEMA}}.local_install;
DROP TABLE IF EXISTS {{SCHEMA}}.local_bootstrap;
DROP TABLE IF EXISTS {{SCHEMA}}.local_credentials;
