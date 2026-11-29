package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type BackfillConfig struct {
	DSN          string
	SourceSchema string
	TargetSchema string
}

// prunedPermissionsSQLArray lists the catalog entries that are
// not enforced and so are excluded from the catalog.
//
// Core still seeds all ten, and this backfill copies
// core's catalog with ON CONFLICT (name) DO UPDATE — so running the tool would
// put every one of them back, along with their role grants. Excluding them
// here means the cutover tool and the schema agree on what the catalog is.
//
// The grants copy is filtered by EXISTENCE in the target catalog rather than by
// name, so it stays correct automatically if this list ever changes.
const prunedPermissionsSQLArray = `ARRAY[
  'org.members.manage_roles','org.members.remove','org.settings.update','org.settings.view',
  'team.delete','team.members.invite','team.members.remove','team.settings.update',
  'team.settings.view','team.update'
]`

func BackfillFromCore(ctx context.Context, cfg BackfillConfig) error {
	if strings.TrimSpace(cfg.DSN) == "" {
		return fmt.Errorf("auth db dsn is required")
	}
	source, err := normalizeIdentifier(cfg.SourceSchema, "llm_api")
	if err != nil {
		return err
	}
	target, err := normalizeIdentifier(cfg.TargetSchema, "tokamak_auth")
	if err != nil {
		return err
	}
	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		return fmt.Errorf("open auth backfill db: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping auth backfill db: %w", err)
	}
	if err := applySQLMigrations(ctx, db, target); err != nil {
		return err
	}
	return applyBackfill(ctx, db, quoteIdent(source), quoteIdent(target))
}

func applyBackfill(ctx context.Context, db *sql.DB, source, target string) error {
	statements := []string{
		fmt.Sprintf(`
INSERT INTO %s.organizations (id, public_id, slug, name, created_at, updated_at)
SELECT id, public_id, slug, name, created_at, updated_at
FROM %s.organizations
ON CONFLICT (id) DO UPDATE SET
  public_id = EXCLUDED.public_id,
  slug = EXCLUDED.slug,
  name = EXCLUDED.name,
  updated_at = EXCLUDED.updated_at`, target, source),
		fmt.Sprintf(`
INSERT INTO %s.users (id, public_id, auth_provider, issuer, subject, username, email, name, picture, created_at, updated_at, deleted_at)
SELECT id,
       'usr_' || id::text,
       auth_provider,
       issuer,
       subject,
       username,
       email,
       name,
       picture,
       created_at,
       updated_at,
       deleted_at
FROM %s.users
ON CONFLICT (id) DO UPDATE SET
  auth_provider = EXCLUDED.auth_provider,
  issuer = EXCLUDED.issuer,
  subject = EXCLUDED.subject,
  username = EXCLUDED.username,
  email = EXCLUDED.email,
  name = EXCLUDED.name,
  picture = EXCLUDED.picture,
  updated_at = EXCLUDED.updated_at,
  deleted_at = EXCLUDED.deleted_at`, target, source),
		fmt.Sprintf(`
UPDATE %s.users u
SET active_organization_id = m.organization_id
FROM (
  SELECT DISTINCT ON (user_id) user_id, organization_id
  FROM %s.organization_members
  ORDER BY user_id, created_at DESC
) m
WHERE u.id = m.user_id`, target, source),
		fmt.Sprintf(`
INSERT INTO %s.memberships (id, organization_id, user_id, role_name, status, created_at, updated_at)
SELECT id, organization_id, user_id, role, 'active', created_at, updated_at
FROM %s.organization_members
ON CONFLICT (organization_id, user_id) DO UPDATE SET
  role_name = EXCLUDED.role_name,
  status = EXCLUDED.status,
  updated_at = EXCLUDED.updated_at`, target, source),
		fmt.Sprintf(`
INSERT INTO %s.refresh_tokens (id, user_id, token_hash, expires_at, revoked_at, created_at)
SELECT id, user_id, token_hash, expires_at, revoked_at, created_at
FROM %s.refresh_tokens
ON CONFLICT (token_hash) DO UPDATE SET
  user_id = EXCLUDED.user_id,
  expires_at = EXCLUDED.expires_at,
  revoked_at = EXCLUDED.revoked_at`, target, source),
		fmt.Sprintf(`
INSERT INTO %s.api_keys (id, user_id, name, prefix, suffix, hash, source, is_system, expires_at, revoked_at, last_used_at, created_at, updated_at)
SELECT id::uuid, user_id, name, prefix, suffix, hash, source, is_system, expires_at, revoked_at, last_used_at, created_at, updated_at
FROM %s.api_keys
ON CONFLICT (hash) DO UPDATE SET
  user_id = EXCLUDED.user_id,
  name = EXCLUDED.name,
  source = EXCLUDED.source,
  is_system = EXCLUDED.is_system,
  expires_at = EXCLUDED.expires_at,
  revoked_at = EXCLUDED.revoked_at,
  last_used_at = EXCLUDED.last_used_at,
  updated_at = EXCLUDED.updated_at`, target, source),
		fmt.Sprintf(`
INSERT INTO %s.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at)
SELECT id, public_id, name, display_name, description, scope_kind, COALESCE(is_system, false), organization_id, created_at, updated_at
FROM %s.rbac_role_definitions
ON CONFLICT (id) DO UPDATE SET
  public_id = EXCLUDED.public_id,
  name = EXCLUDED.name,
  display_name = EXCLUDED.display_name,
  description = EXCLUDED.description,
  scope_kind = EXCLUDED.scope_kind,
  is_system = EXCLUDED.is_system,
  organization_id = EXCLUDED.organization_id,
  updated_at = EXCLUDED.updated_at`, target, source),
		fmt.Sprintf(`
INSERT INTO %s.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at)
SELECT id, public_id, name, description, scope_kind, resource, action, created_at
FROM %s.rbac_permission_catalog
WHERE name <> ALL (%s)
ON CONFLICT (name) DO UPDATE SET
  public_id = EXCLUDED.public_id,
  description = EXCLUDED.description,
  scope_kind = EXCLUDED.scope_kind,
  resource = EXCLUDED.resource,
  action = EXCLUDED.action`, target, source, prunedPermissionsSQLArray),
		fmt.Sprintf(`
INSERT INTO %s.rbac_role_grants (role_id, permission_id, granted_at)
SELECT g.role_id, g.permission_id, g.granted_at
FROM %s.rbac_role_grants g
WHERE EXISTS (SELECT 1 FROM %s.rbac_permission_catalog p WHERE p.id = g.permission_id)
ON CONFLICT (role_id, permission_id) DO UPDATE SET granted_at = EXCLUDED.granted_at`, target, source, target),
		fmt.Sprintf(`
INSERT INTO %s.rbac_assignments (id, public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, granted_by_user_id, granted_at, expires_at)
SELECT id, public_id, principal_kind, principal_id::text, role_id, scope_kind, scope_id, granted_by_user_id, granted_at, expires_at
FROM %s.rbac_assignments
ON CONFLICT (id) DO UPDATE SET
  public_id = EXCLUDED.public_id,
  principal_kind = EXCLUDED.principal_kind,
  principal_id = EXCLUDED.principal_id,
  role_id = EXCLUDED.role_id,
  scope_kind = EXCLUDED.scope_kind,
  scope_id = EXCLUDED.scope_id,
  granted_by_user_id = EXCLUDED.granted_by_user_id,
  -- role_code is reset so the trigger re-derives it from the refreshed
  -- role_id. Without this a re-run after a source-side role reassignment
  -- leaves a code describing the old role, and the post-drop resolver reads
  -- the code.
  role_code = NULL,
  -- Recovery principals must not carry an expiry (000021). Copying legacy rows
  -- verbatim would re-set the very expiries that migration cleared and the
  -- store now refuses to accept.
  --
  -- Schema-qualified: this connection opens the raw DSN without a search_path
  -- (unlike migrate.go), so an unqualified RBAC table here is a hard
  -- "relation does not exist".
  expires_at = CASE
    WHEN EXISTS (
      SELECT 1 FROM %s.rbac_role_definitions r
      WHERE r.id = EXCLUDED.role_id
        AND (r.name = 'owner'
             OR (EXCLUDED.scope_kind = 'platform' AND EXISTS (
                   SELECT 1 FROM %s.rbac_role_grants g
                   JOIN %s.rbac_permission_catalog p ON p.id = g.permission_id
                   WHERE g.role_id = r.id
                     AND p.name IN ('admin.users.manage','admin.workspace.manage','org.admin'))))
    ) THEN NULL
    ELSE EXCLUDED.expires_at
  END`, target, source, target, target, target),
		fmt.Sprintf(`
INSERT INTO %s.rbac_meta (id, schema_version, updated_at)
SELECT id, schema_version, updated_at
FROM %s.rbac_meta
ON CONFLICT (id) DO UPDATE SET
  schema_version = EXCLUDED.schema_version,
  updated_at = EXCLUDED.updated_at`, target, source),
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin auth backfill: %w", err)
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply auth backfill: %w", err)
		}
	}
	for _, table := range []string{"organizations", "users", "memberships", "rbac_role_definitions", "rbac_permission_catalog", "rbac_assignments"} {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(
			"SELECT setval(pg_get_serial_sequence('%s.%s', 'id'), COALESCE((SELECT MAX(id) FROM %s.%s), 1), true)",
			strings.Trim(target, `"`), table, target, table,
		)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("reset auth sequence %s: %w", table, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit auth backfill: %w", err)
	}
	return nil
}
