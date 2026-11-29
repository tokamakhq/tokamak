-- 000001 down: remove everything the auth baseline created.
--
-- DESTRUCTIVE: drops every auth table (users, organizations, memberships, API
-- keys, RBAC, sessions, SSO, identity events...) and its data. It leaves the
-- schema and schema_migrations in place so the runner can re-apply the
-- baseline. Use only to reset a development or test database.
--
-- Tables go first (CASCADE removes their triggers, sequences and indexes), then
-- the trigger and helper functions.
DROP TABLE IF EXISTS {{SCHEMA}}.api_key_agent_revisions CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.api_key_binding_policy CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.api_key_issuance_events CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.api_keys CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.application_delegations CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.cli_login_sessions CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.directory_tokens CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.email_login_challenges CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.identity_event_floor CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.identity_events CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.idp_sync_runs CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.invite_requests CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.mcp_clients CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.mcp_organization_settings CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.mcp_read_grants CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.mcp_read_tokens CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.mcp_service_tokens CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.memberships CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.org_provisioning_intents CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.organization_applications CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.organizations CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.provider_api_keys CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_assignments CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_audit_log CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_meta CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_permission_catalog CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_role_definitions CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_role_grants CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_role_hierarchy CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.rbac_scope_role_grants CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.refresh_tokens CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.service_accounts CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.service_tokens CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.sessions CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.signin_settings CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.sso_alias_domains CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.sso_connection_domains CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.sso_connections CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.users CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.api_key_agent_revisions_append_only() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.api_keys_agent_revision_monotone() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.api_keys_container_is_immutable() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.api_keys_default_team_is_immutable() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.api_keys_record_agent_revision() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.api_keys_team_matches_owner() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.auth_api_key_binding_is_immutable() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.auth_api_key_requires_binding() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_event(org bigint, event_kind text, uid bigint, payload jsonb) CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_event_assignment(r {{SCHEMA}}.rbac_assignments, event_kind text) CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_events_applications() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_events_assignments() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_events_credentials() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_events_delegations() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_events_memberships() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_events_organizations() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.identity_events_users() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.rbac_assignments_sync_role_code() CASCADE;
DROP FUNCTION IF EXISTS {{SCHEMA}}.service_accounts_container_is_immutable() CASCADE;
