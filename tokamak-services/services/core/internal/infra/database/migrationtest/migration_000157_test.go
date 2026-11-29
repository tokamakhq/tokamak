package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/infra/database/repository/organizationrepo"
	"tokamak/core/internal/infra/database/transaction"
)

func orgRepo(t *testing.T) (*Harness, *gorm.DB, *organizationrepo.PostgresRepository) {
	t.Helper()
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return h, gdb, organizationrepo.NewPostgresRepository(transaction.NewDatabase(gdb))
}

// SetMemberDisabled is a conditional write: it reports a change only for the
// transition it makes, and keeps the role.
func Test000157_SetMemberDisabledIsConditional(t *testing.T) {
	h, _, repo := orgRepo(t)
	ctx := context.Background()
	owner := seedUser(t, h, "cond-owner")
	member := seedUser(t, h, "cond-member")
	org := seedOrg(t, h, "org_"+padID("cond"), "cond", &owner)
	seedMember(t, h, org, member, "admin")
	by := uint(owner)

	changed, err := repo.SetMemberDisabled(ctx, uint(org), uint(member), true, &by, time.Now())
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = repo.SetMemberDisabled(ctx, uint(org), uint(member), true, &by, time.Now())
	require.NoError(t, err)
	require.False(t, changed, "disabling a disabled member changes nothing")

	m, err := repo.GetMembership(ctx, uint(org), uint(member))
	require.NoError(t, err)
	require.NotNil(t, m.DisabledAt)
	require.Equal(t, owner, int64(*m.DisabledBy))
	require.Equal(t, "admin", string(m.Role))

	// A role write while disabled keeps the state (ON CONFLICT updates role only).
	m.Role = "member"
	require.NoError(t, repo.UpsertOrganizationMember(ctx, m))
	m, err = repo.GetMembership(ctx, uint(org), uint(member))
	require.NoError(t, err)
	require.NotNil(t, m.DisabledAt, "a role change must not re-enable")

	// The member's org drops out of their own switcher list.
	views, err := repo.ListOrganizationsForUser(ctx, uint(member))
	require.NoError(t, err)
	require.Empty(t, views)

	changed, err = repo.SetMemberDisabled(ctx, uint(org), uint(member), false, nil, time.Now())
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = repo.SetMemberDisabled(ctx, uint(org), uint(member), false, nil, time.Now())
	require.NoError(t, err)
	require.False(t, changed)
	m, err = repo.GetMembership(ctx, uint(org), uint(member))
	require.NoError(t, err)
	require.Nil(t, m.DisabledAt)
	require.Nil(t, m.DisabledBy)
}

// Two concurrent disables: exactly one reports the change (and so emits the
// outbox fact). The second blocks on the first's row lock — observed through
// pg_stat_activity, not a sleep — and, re-evaluating the predicate against the
// committed row, matches nothing.
func Test000157_ConcurrentDisablesChangeOnce(t *testing.T) {
	h, gdb, repo := orgRepo(t)
	ctx := context.Background()
	owner := seedUser(t, h, "race-owner")
	member := seedUser(t, h, "race-member")
	org := seedOrg(t, h, "org_"+padID("race"), "race", &owner)
	seedMember(t, h, org, member, "member")

	txA := gdb.Begin()
	require.NoError(t, txA.Error)
	defer txA.Rollback()
	var pidA int
	require.NoError(t, txA.Raw(`SELECT pg_backend_pid()`).Scan(&pidA).Error)
	changedA, err := repo.SetMemberDisabled(transaction.WithTx(ctx, txA), uint(org), uint(member), true, nil, time.Now())
	require.NoError(t, err)
	require.True(t, changedA)

	type result struct {
		changed bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		c, err := repo.SetMemberDisabled(ctx, uint(org), uint(member), true, nil, time.Now())
		done <- result{c, err}
	}()

	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int64
		require.NoError(t, h.DB.QueryRow(`
SELECT count(*) FROM pg_stat_activity
WHERE wait_event_type = 'Lock' AND $1 = ANY(pg_blocking_pids(pid))`, pidA).Scan(&waiting))
		if waiting > 0 {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("second disable finished without waiting on the first: %+v", r)
		default:
		}
		require.True(t, time.Now().Before(deadline), "second disable never blocked on the first's row lock")
		time.Sleep(20 * time.Millisecond)
	}
	require.NoError(t, txA.Commit().Error)

	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.False(t, r.changed, "both concurrent disables reported a change")
	case <-time.After(30 * time.Second):
		t.Fatal("second disable did not finish after the first committed")
	}
}

// ListMemberTeams: one read, archived teams left out, paths root-first.
func Test000157_ListMemberTeamsPaths(t *testing.T) {
	h, _, repo := orgRepo(t)
	ctx := context.Background()
	owner := seedUser(t, h, "teams-owner")
	member := seedUser(t, h, "teams-member")
	org := seedOrg(t, h, "org_"+padID("teams"), "teams", &owner)
	seedMember(t, h, org, member, "member")
	kind := h.QueryInt(t, `SELECT id FROM team_kinds WHERE organization_id IS NULL ORDER BY id LIMIT 1`)
	team := func(slug, name string, parent *int64, archived bool) int64 {
		var id int64
		require.NoError(t, h.DB.QueryRow(`
INSERT INTO teams (public_id, organization_id, name, slug, kind_id, owner_id, parent_team_id, ancestor_ids, archived_at)
VALUES ('team_'||$1::text, $2, $3, $1::text, $4, $5, $6::bigint,
        CASE WHEN $6::bigint IS NULL THEN '{}'::bigint[] ELSE (SELECT ancestor_ids || id FROM teams WHERE id = $6::bigint) END,
        CASE WHEN $7 THEN now() END) RETURNING id`,
			slug, org, name, kind, owner, parent, archived).Scan(&id))
		h.Exec(t, `INSERT INTO team_members (public_id, team_id, user_id, role) VALUES ('tm_'||$1::text, $2, $3, 'member')`, slug, id, member)
		return id
	}
	eng := team("eng", "Engineering", nil, false)
	research := team("research", "Research", &eng, false)
	team("ml", "ML", &research, false)
	team("old", "Old", nil, true)

	got, err := repo.ListMemberTeams(ctx, uint(org))
	require.NoError(t, err)
	paths := []string{}
	for _, mt := range got[uint(member)] {
		paths = append(paths, mt.Path)
	}
	require.ElementsMatch(t, []string{"Engineering", "Engineering / Research", "Engineering / Research / ML"}, paths)
	require.Empty(t, got[uint(owner)])
}
