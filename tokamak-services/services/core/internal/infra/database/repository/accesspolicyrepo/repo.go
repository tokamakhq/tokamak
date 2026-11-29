// Package accesspolicyrepo reads the access_policies table
// into domain/accesspolicy sets. It is READ-ONLY and has one caller today:
// the `tokamak/auto` router, which filters its candidates through the
// subject's policies so it never dispatches a model an organization excluded.
// Direct model requests do not consult it yet; no write
// path exists, so the api_key containment check the schema describes stays owed
// by whichever change adds one.
package accesspolicyrepo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/accesspolicy"
	"tokamak/core/internal/domain/modelrouter"
)

// PostgresRepository loads the policies that apply to a request subject.
type PostgresRepository struct {
	db *gorm.DB
}

// NewPostgresRepository wires the repository.
func NewPostgresRepository(db *gorm.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

var _ modelrouter.AccessPolicies = (*PostgresRepository)(nil)

type policyRow struct {
	ScopeKind        string `gorm:"column:scope_kind"`
	AllowedModels    []byte `gorm:"column:allowed_models"`
	AllowedProviders []byte `gorm:"column:allowed_providers"`
	EnforcementMode  string `gorm:"column:enforcement_mode"`
}

// applicableSQL selects every enabled policy on the five attach points that
// can apply to one request. The tenant-scoped kinds also match on the owning
// organization, so a policy another organization owns never narrows this
// one — the schema's trigger enforces that for team and user targets, and the
// filter covers api_key targets, which have no trigger.
const applicableSQL = `SELECT scope_kind, allowed_models, allowed_providers, enforcement_mode
FROM access_policies
WHERE enabled AND (
	scope_kind = 'platform'
	OR (scope_kind = 'org' AND target_org_id = @org)
	OR (scope_kind = 'team' AND organization_id = @org AND target_team_id = @team)
	OR (scope_kind = 'user' AND organization_id = @org AND target_user_id = @user)
	OR (scope_kind = 'api_key' AND organization_id = @org AND target_api_key_id::text = @key)
)`

// Load implements modelrouter.AccessPolicies.
func (r *PostgresRepository) Load(ctx context.Context, subject modelrouter.Subject) (accesspolicy.Set, error) {
	var team any
	if subject.TeamID != nil {
		team = *subject.TeamID
	}
	var rows []policyRow
	err := r.db.WithContext(ctx).Raw(applicableSQL, map[string]any{
		"org":  subject.OrganizationID,
		"team": team,
		"user": subject.UserID,
		"key":  subject.APIKeyID,
	}).Scan(&rows).Error
	if err != nil {
		return accesspolicy.Set{}, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
			"failed to load access policies", "6d2a9f14-8c3e-4b71-a0d5-1e9f7b2c4a01")
	}
	policies := make([]accesspolicy.Policy, 0, len(rows))
	for _, row := range rows {
		p := accesspolicy.Policy{
			ScopeKind:       accesspolicy.ScopeKind(row.ScopeKind),
			EnforcementMode: accesspolicy.EnforcementMode(row.EnforcementMode),
		}
		if err := decodeList(row.AllowedModels, &p.AllowedModels); err != nil {
			return accesspolicy.Set{}, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
				"access policy has an unreadable allowed_models list", "6d2a9f14-8c3e-4b71-a0d5-1e9f7b2c4a02")
		}
		if err := decodeList(row.AllowedProviders, &p.AllowedProviders); err != nil {
			return accesspolicy.Set{}, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err,
				"access policy has an unreadable allowed_providers list", "6d2a9f14-8c3e-4b71-a0d5-1e9f7b2c4a03")
		}
		policies = append(policies, p)
	}
	return accesspolicy.NewSet(policies...), nil
}

func decodeList(raw []byte, into *[]string) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, into)
}
