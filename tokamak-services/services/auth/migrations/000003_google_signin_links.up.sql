SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS {{SCHEMA}}.google_signin_links (
    subject text PRIMARY KEY,
    user_id bigint NOT NULL UNIQUE REFERENCES {{SCHEMA}}.users (id) ON DELETE CASCADE
);
