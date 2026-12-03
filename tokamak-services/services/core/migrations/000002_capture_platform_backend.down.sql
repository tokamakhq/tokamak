-- Development only: production never relies on a down-migration (R6).
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS {{SCHEMA}}.capture_platform_backend;
