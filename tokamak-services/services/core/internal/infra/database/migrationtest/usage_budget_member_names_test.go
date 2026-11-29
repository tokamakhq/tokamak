package migrationtest

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/infra/database/repository/usagelimitsrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// The spending-target picker labels members with memberDisplayNameSQL. Its
// email step is load-bearing: every account provisioned since June 2026 arrives
// through the gateway delegation, whose claim set carries an email but no name
// and no preferred_username, so core's self-heal writes a row with nothing else
// to show. Before this fallback those members rendered as "Member 193934" — on
// a production directory that was the majority of them.
func TestBudgetWorkspaceMemberDisplayNames(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	require.True(t, h.HasColumn(t, "users", "username"), "the fallback chain reads users.username")

	owner := seedUser(t, h, "display-name-owner")
	orgID := seedOrg(t, h, "org_display_names_0001", "display-names", &owner)

	// One row per branch of the chain, plus the cases that must NOT change.
	type seed struct {
		subject        string
		name, username any
		email          any
		want, why      string
	}
	seeds := []seed{
		{"dn-real-name", "Long Casey Dinh", "long@example.com", "long@example.com", "Long Casey Dinh",
			"a real name always wins"},
		{"dn-username-addr", nil, "minh@corp.test", "minh@corp.test", "minh",
			"username is an address in practice; show its local part, not the whole thing"},
		{"dn-email-only", nil, nil, "do@corp.test", "do",
			"the delegation-provisioned case: an email and nothing else"},
		{"dn-empty-strings", "", "", "zhenghao@corp.test", "zhenghao",
			"empty strings must fall through exactly like NULL"},
		{"dn-handle", nil, "operator", nil, "operator",
			"a handle has no @, so split_part returns it intact"},
		{"dn-plus-tag", nil, nil, "first.last+tag@sub.corp.test", "first.last+tag",
			"split on the FIRST @ only, keeping the whole local part"},
	}

	ids := make([]int64, len(seeds))
	for i, s := range seeds {
		require.NoError(t, h.DB.QueryRow(`
INSERT INTO users (issuer, subject, name, username, email, created_at, updated_at)
VALUES ('test', $1::text, $2, $3, $4, now(), now()) RETURNING id`,
			s.subject, s.name, s.username, s.email).Scan(&ids[i]))
		seedMember(t, h, orgID, ids[i], "member")
	}

	// A member with no address at all still needs some label. Inserted
	// separately because email is NOT NULL for ordinary rows on some
	// deployments; skip the case rather than assert a shape the schema forbids.
	var noAddress int64
	noAddressErr := h.DB.QueryRow(`
INSERT INTO users (issuer, subject, name, username, email, created_at, updated_at)
VALUES ('test', 'dn-no-address', NULL, NULL, NULL, now(), now()) RETURNING id`).Scan(&noAddress)
	if noAddressErr == nil {
		seedMember(t, h, orgID, noAddress, "member")
	}

	// Seeded at 106, read at the version the repository queries.
	h.MigrateTo(t, baselineVersion)
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	repo := usagelimitsrepo.NewRepository(transaction.NewDatabase(gdb))
	workspace, err := repo.BudgetWorkspace(context.Background(), uint(orgID), time.Now().UTC())
	require.NoError(t, err)

	got := map[int64]string{}
	for _, target := range workspace.Targets {
		if target.ScopeKind == usagelimits.ScopeUser {
			got[int64(target.ID)] = target.Name
		}
	}

	for i, s := range seeds {
		require.Equal(t, s.want, got[ids[i]], "%s: %s", s.subject, s.why)
	}
	if noAddressErr == nil {
		require.Equal(t, "Member "+strconv.FormatInt(noAddress, 10), got[noAddress],
			"a row with no address at all still needs a label")
	}

	// Nothing in the directory should surface a raw address: the whole point is
	// that an operator reads a person, not a mailbox or a row id.
	for id, label := range got {
		require.NotContains(t, label, "@", "member %d rendered a full address: %q", id, label)
	}
}
