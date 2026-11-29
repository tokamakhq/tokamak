package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"tokamak/auth/internal/domain/mcpgrant"
)

// mcpReadCommitted is the isolation every MCP transaction that locks a row
// and then counts or reads state other writers changed runs at. Each
// statement after the lock must see what the lock holder committed: the
// 25-connection cap, the token cap and the MCP switch rely on it. It is set
// explicitly so a database default of REPEATABLE READ or SERIALIZABLE cannot
// silently turn those reads into stale snapshots.
var mcpReadCommitted = &sql.TxOptions{Isolation: sql.LevelReadCommitted}

// mcpEnabledWhere decides whether MCP is on for organization o. An explicit
// settings row decides; without one, a personal organization is on (its only
// member is its owner, who approves each connection) and a shared one is off
// until an org.admin enables it.
const mcpEnabledWhere = `COALESCE((SELECT ms.enabled FROM mcp_organization_settings ms WHERE ms.organization_id = o.id), o.is_personal)`

// mcpDefaultEnabled is the value a first settings row takes for the switch
// when another setting creates it, so saving identity domains or the legacy
// email actor never flips a personal organization's default off.
const mcpDefaultEnabled = `o.is_personal`

// Settings remain readable while MCP is off, but only by live human members.
const mcpSettingsMember = `FROM organizations o JOIN memberships m ON m.organization_id = o.id
 JOIN users u ON u.id = m.user_id WHERE o.id = $1 AND u.id = $2
 AND o.deleted_at IS NULL AND o.archived_at IS NULL AND m.status = 'active' AND m.deleted_at IS NULL
 AND u.deleted_at IS NULL AND u.disabled_at IS NULL AND u.principal_kind = 'human' AND u.auth_provider <> 'service_account'`

// mcpIdentityDomains reads an organization's identity domains (none when it
// has no settings row yet).
const mcpIdentityDomains = `COALESCE((SELECT ms.identity_domains FROM mcp_organization_settings ms WHERE ms.organization_id = o.id), '[]'::jsonb)`

const mcpLegacyEmailActor = `COALESCE((SELECT ms.legacy_email_actor FROM mcp_organization_settings ms WHERE ms.organization_id = o.id), false)`

// SetMCPLegacyEmailActor turns the legacy email actor path on or off,
// leaving the rest of the settings as they were.
func (s *Store) SetMCPLegacyEmailActor(ctx context.Context, userID, orgID int64, on bool) (mcpgrant.OrganizationSettings, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO mcp_organization_settings (organization_id, enabled, legacy_email_actor, updated_by)
 SELECT o.id, `+mcpDefaultEnabled+`, $3, $2 `+mcpSettingsMember+`
 ON CONFLICT (organization_id) DO UPDATE
 SET legacy_email_actor = EXCLUDED.legacy_email_actor, updated_by = EXCLUDED.updated_by, updated_at = now()`, orgID, userID, on)
	if err != nil {
		return mcpgrant.OrganizationSettings{}, fmt.Errorf("save legacy email actor: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	s.auditApplication(ctx, userID, "mcp.legacy_email_actor_changed", orgID, map[string]any{"legacy_email_actor": on})
	return s.MCPOrganizationSettings(ctx, userID, orgID)
}

func (s *Store) MCPOrganizationSettings(ctx context.Context, userID, orgID int64) (mcpgrant.OrganizationSettings, error) {
	settings := mcpgrant.OrganizationSettings{OrganizationID: orgID}
	var domains []byte
	err := s.db.QueryRowContext(ctx, `SELECT `+mcpEnabledWhere+`, `+mcpIdentityDomains+`, `+mcpLegacyEmailActor+` `+mcpSettingsMember, orgID, userID).Scan(&settings.Enabled, &domains, &settings.LegacyEmailActor)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, mcpgrant.ErrForbidden
	}
	if err != nil {
		return settings, fmt.Errorf("read organization MCP settings: %w", err)
	}
	if err := json.Unmarshal(domains, &settings.IdentityDomains); err != nil {
		return settings, fmt.Errorf("decode organization identity domains: %w", err)
	}
	return settings, nil
}

// SetMCPIdentityDomains replaces an organization's identity domains (already
// normalized), leaving its MCP switch as it was.
func (s *Store) SetMCPIdentityDomains(ctx context.Context, userID, orgID int64, domains []string) (mcpgrant.OrganizationSettings, error) {
	encoded, err := json.Marshal(domains)
	if err != nil {
		return mcpgrant.OrganizationSettings{}, fmt.Errorf("encode identity domains: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO mcp_organization_settings (organization_id, enabled, identity_domains, updated_by)
 SELECT o.id, `+mcpDefaultEnabled+`, $3::jsonb, $2 `+mcpSettingsMember+`
 ON CONFLICT (organization_id) DO UPDATE
 SET identity_domains = EXCLUDED.identity_domains, updated_by = EXCLUDED.updated_by, updated_at = now()`, orgID, userID, string(encoded))
	if err != nil {
		return mcpgrant.OrganizationSettings{}, fmt.Errorf("save organization identity domains: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	return s.MCPOrganizationSettings(ctx, userID, orgID)
}

func (s *Store) SetMCPOrganizationSettings(ctx context.Context, userID, orgID int64, enabled bool) (mcpgrant.OrganizationSettings, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	settings := mcpgrant.OrganizationSettings{OrganizationID: orgID, Enabled: enabled}
	tx, err := s.db.BeginTx(ctx, mcpReadCommitted)
	if err != nil {
		return settings, fmt.Errorf("begin organization MCP settings: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	// Serialize with grant creation so disabling cannot leave a new grant
	// created from an earlier enabled snapshot after revocation completes.
	err = tx.QueryRowContext(ctx, `SELECT o.id `+mcpSettingsMember+` FOR UPDATE OF o`, orgID, userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, mcpgrant.ErrForbidden
	}
	if err != nil {
		return settings, fmt.Errorf("lock MCP organization: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_organization_settings (organization_id, enabled, updated_by)
 VALUES ($1, $2, $3) ON CONFLICT (organization_id) DO UPDATE
 SET enabled = EXCLUDED.enabled, updated_by = EXCLUDED.updated_by, updated_at = now()`, orgID, enabled, userID); err != nil {
		return settings, fmt.Errorf("save organization MCP settings: %w", err)
	}
	if !enabled {
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_read_grants SET revoked_at = now() WHERE organization_id = $1 AND revoked_at IS NULL`, orgID); err != nil {
			return settings, fmt.Errorf("revoke disabled organization MCP grants: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_service_tokens SET revoked_at = now() WHERE organization_id = $1 AND revoked_at IS NULL`, orgID); err != nil {
			return settings, fmt.Errorf("revoke disabled organization MCP tokens: %w", err)
		}
	}
	return settings, tx.Commit()
}
