-- 000002 down: remove local password credentials.
--
-- DESTRUCTIVE: every local password is lost; the users themselves remain.
DROP TABLE IF EXISTS {{SCHEMA}}.local_credentials;
