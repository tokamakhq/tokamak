-- Disposable local identities only. No membership, RBAC or financial writes.
-- Run exclusively through seed-customer-ux.ps1, which checks the Compose project.
SET lock_timeout = '5s';
BEGIN;
INSERT INTO tokamak_auth.users (auth_provider, issuer, subject, username, email, name)
SELECT 'preview_local', 'customer-ux-fixture', person, 'ux-' || person,
       'ux-' || person || '@example.invalid', 'UX ' || initcap(person)
FROM unnest(ARRAY['member', 'billing', 'custom', 'personal', 'recipient']) AS person
ON CONFLICT (issuer, subject) DO NOTHING;
INSERT INTO llm_api.users (id, auth_provider, issuer, subject, username, email, name)
SELECT id, auth_provider, issuer, subject, username, email, name
FROM tokamak_auth.users WHERE issuer = 'customer-ux-fixture'
ON CONFLICT (id) DO NOTHING;
SELECT setval(pg_get_serial_sequence('llm_api.users', 'id'), (SELECT max(id) FROM llm_api.users), true);
COMMIT;
