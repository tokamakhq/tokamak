package usagelimitsrepo

import (
	"context"
	"time"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/usagelimits"
)

// memberDisplayNameSQL labels a member for the budget/spending-target picker.
//
// The chain is real name, then the local part of whatever address we hold, then
// the id. The EMAIL step is what matters: every account provisioned since June
// 2026 arrives through the gateway delegation, whose claim set carries
// tokamak.principal.email but no name and no preferred_username, so core's
// self-heal writes a row with an email and nothing else. Without this step
// those members render as "Member 193934" — a number no operator can act on —
// and on this deployment that is the majority of the directory, not an edge
// case.
//
// The local part rather than the whole address, and applied to username too:
// username is in practice a copy of the email, so stripping the domain in one
// branch and not the other would show "do" beside "minh@corp.test" in the same
// list. split_part on a value with no "@" returns it unchanged, so a genuine
// handle survives.
//
// The id fallback stays as a guard for a row with no address at all, which
// nothing produces today.
// serviceAccountProvider marks an agent's backing principal (user.ProvisionServicePrincipalByID).
const serviceAccountProvider = "service_account"

const memberDisplayNameSQL = `u.id, COALESCE(
	NULLIF(u.name, ''),
	NULLIF(split_part(COALESCE(NULLIF(u.username, ''), u.email, ''), '@', 1), ''),
	'Member ' || u.id::text
) AS name`

func (r *Repository) BudgetWorkspace(ctx context.Context, orgID uint, now time.Time) (*usagelimits.BudgetWorkspace, error) {
	out := &usagelimits.BudgetWorkspace{OrganizationID: orgID, Targets: []usagelimits.BudgetTarget{}, Windows: []usagelimits.Window{}, Inherited: []usagelimits.Policy{}}
	var err error
	var zones []string
	out.Policies, err = r.ListPoliciesForOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if out.Policies == nil {
		out.Policies = []usagelimits.Policy{}
	}
	db := r.conn(ctx).WithContext(ctx)
	var org usagelimits.BudgetTarget
	if err = db.Table("organizations").Select("id, name").Where("id = ?", orgID).Take(&org).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load budget organization", "0ddba718-be8f-40aa-b088-e877dad1190f")
	}
	org.ScopeKind = usagelimits.ScopeOrganization
	out.Targets = append(out.Targets, org)
	var members []usagelimits.BudgetTarget
	if err = db.Table("users u").Select(memberDisplayNameSQL).Joins("JOIN organization_members m ON m.user_id = u.id").Where("m.organization_id = ?", orgID).Order("u.id").Scan(&members).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load budget members", "1b452f77-dd31-4b6c-a80d-2ac9c89f2e76")
	}
	for _, member := range members {
		member.ScopeKind = usagelimits.ScopeUser
		out.Targets = append(out.Targets, member)
	}
	var teams []usagelimits.BudgetTarget
	if err = db.Table("teams").Select("id, name").Where("organization_id = ? AND archived_at IS NULL", orgID).Order("id").Scan(&teams).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load budget teams", "e960008c-b6fc-4ad4-9f19-3f605231ba1e")
	}
	for _, team := range teams {
		team.ScopeKind = usagelimits.ScopeTeam
		out.Targets = append(out.Targets, team)
	}
	ids := make([]int64, 0, len(out.Policies))
	for _, policy := range out.Policies {
		ids = append(ids, policy.ID)
	}
	out.Periods = []usagelimits.PeriodStatus{}
	if len(ids) > 0 {
		// Rolling buckets that closed on an earlier day still count toward the
		// trailing range, so for rolling budgets only the read reaches back
		// MaxRollingDays; every other kind needs just the windows open now,
		// which is also what Windows reports to older clients.
		rolling := []int64{0}
		for _, policy := range out.Policies {
			if usagelimits.NormalizedWindowKind(policy.WindowKind) == usagelimits.WindowRolling {
				rolling = append(rolling, policy.ID)
			}
		}
		var recent []usagelimits.Window
		if err = db.Where("policy_id IN ? AND status = 'active' AND (window_end > ? OR (policy_id IN ? AND window_start >= ?))",
			ids, now, rolling, now.AddDate(0, 0, -(usagelimits.MaxRollingDays+1))).Order("policy_id, subject_key, window_start DESC").Find(&recent).Error; err != nil {
			return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load budget windows", "4aca58ac-e348-4afd-a6e1-dec134995e13")
		}
		for _, w := range recent {
			if !w.WindowStart.After(now) && w.WindowEnd.After(now) {
				out.Windows = append(out.Windows, w)
			}
		}
		for _, policy := range out.Policies {
			out.Periods = append(out.Periods, usagelimits.SummarizePeriods(policy, recent, now)...)
		}
	}
	// Agents have no membership row. Label the agents this organization
	// budgets directly, plus any agent principal holding a window on one of its
	// budgets: a per-member budget also meters the organization's agents under
	// user:<id>, and without a target they read as former members.
	windowPrincipals := []uint{0}
	for _, w := range out.Windows {
		if id, ok := usagelimits.SubjectUserID(w.SubjectKey); ok {
			windowPrincipals = append(windowPrincipals, id)
		}
	}
	for _, period := range out.Periods {
		if id, ok := usagelimits.SubjectUserID(period.SubjectKey); ok {
			windowPrincipals = append(windowPrincipals, id)
		}
	}
	var agents []usagelimits.BudgetTarget
	if err = db.Table("users u").Select("u.id, COALESCE(NULLIF(u.name, ''), 'Agent ' || u.id::text) AS name").
		Where("u.id IN (SELECT scope_id FROM usage_limit_policies WHERE scope_kind = ? AND organization_id = ?) OR (u.auth_provider = ? AND u.id IN ?)",
			usagelimits.ScopeAgent, orgID, serviceAccountProvider, windowPrincipals).
		Order("u.id").Scan(&agents).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load budget agents", "4f0b6d2e-8a3c-4c1e-9b7a-2d5e6f1a8c30")
	}
	for _, agent := range agents {
		agent.ScopeKind = usagelimits.ScopeAgent
		out.Targets = append(out.Targets, agent)
	}
	if err = db.Table("organizations").Where("id = ?", orgID).Pluck("budget_time_zone", &zones).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load budget time zone", "9d3c2b71-6f0e-4a8d-b5c4-2e1f0a9b8c7d")
	}
	out.BudgetTimeZone = usagelimits.DefaultTimeZone
	if len(zones) == 1 && zones[0] != "" {
		out.BudgetTimeZone = zones[0]
	}
	// Platform policies are inherited read-only. Legacy global member policies
	// are visible for explanation but never become tenant-managed rows.
	if err = db.Where("enabled = true AND (scope_kind = ? OR (scope_kind = ? AND organization_id IS NULL AND scope_id IN (SELECT user_id FROM organization_members WHERE organization_id = ?)))", usagelimits.ScopePlatform, usagelimits.ScopeUser, orgID).Order("id").Find(&out.Inherited).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to load inherited budgets", "55248aac-5831-48c6-8a8d-edd4ee31efc4")
	}
	return out, nil
}

func (r *Repository) SetBudgetTimeZone(ctx context.Context, orgID uint, zone string) error {
	res := r.conn(ctx).WithContext(ctx).Table("organizations").Where("id = ?", orgID).Update("budget_time_zone", zone)
	if res.Error != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, res.Error, "failed to save budget time zone", "c5a1e0f4-3b7d-4e29-9a61-7d8f2c4b0e13")
	}
	return nil
}
