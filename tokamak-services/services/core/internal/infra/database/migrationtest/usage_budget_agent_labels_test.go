package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/repository/usagelimitsrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// A per-member budget meters the organization's agents too, keyed user:<id> on
// their service-account principal. Agents have no membership row, so before
// this the workspace only labelled agents with their own agent budget and the
// rest rendered as "Former member #<id>" on the budget detail page.
func TestBudgetWorkspaceLabelsAgentsHoldingPerMemberWindows(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	owner := seedUser(t, h, "agent-labels-owner")
	orgID := seedOrg(t, h, "org_agent_labels_0001", "agent-labels", &owner)
	seedMember(t, h, orgID, owner, "owner")

	principal := func(subject, name, provider string) int64 {
		var id int64
		require.NoError(t, h.DB.QueryRow(`
INSERT INTO users (issuer, subject, name, email, auth_provider, created_at, updated_at)
VALUES ('test', $1::text, $2, $3, $4, now(), now()) RETURNING id`,
			subject, name, subject+"@example.invalid", provider).Scan(&id))
		return id
	}
	agent := principal("agent-labels-reviewer", "jan-pr-reviewer", "service_account")
	idleAgent := principal("agent-labels-idle", "idle-agent", "service_account")
	formerMember := principal("agent-labels-former", "Former Person", "keycloak")

	var policyID int64
	require.NoError(t, h.DB.QueryRow(`
INSERT INTO usage_limit_policies (scope_kind, scope_id, allocation, window_seconds, limit_usd)
VALUES ('organization', $1, 'per_user', 18000, 150) RETURNING id`, orgID).Scan(&policyID))
	now := time.Now().UTC()
	for _, subject := range []int64{owner, agent, formerMember} {
		h.Exec(t, `INSERT INTO usage_limit_windows (policy_id, subject_key, window_start, window_end) VALUES ($1, $2, $3, $4)`,
			policyID, "user:"+itoa(subject), now.Add(-time.Hour), now.Add(4*time.Hour))
	}

	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	workspace, err := usagelimitsrepo.NewRepository(transaction.NewDatabase(gdb)).BudgetWorkspace(context.Background(), uint(orgID), now)
	require.NoError(t, err)

	kinds := map[int64]usagelimits.ScopeKind{}
	names := map[int64]string{}
	for _, target := range workspace.Targets {
		if target.ScopeKind == usagelimits.ScopeUser || target.ScopeKind == usagelimits.ScopeAgent {
			kinds[int64(target.ID)] = target.ScopeKind
			names[int64(target.ID)] = target.Name
		}
	}
	require.Equal(t, usagelimits.ScopeUser, kinds[owner])
	require.Equal(t, usagelimits.ScopeAgent, kinds[agent], "an agent spending under a per-member budget is labelled")
	require.Equal(t, "jan-pr-reviewer", names[agent])
	require.NotContains(t, kinds, idleAgent, "an agent with no window and no agent budget is not listed")
	require.NotContains(t, kinds, formerMember, "a person who left stays a former member, never an agent")
}
