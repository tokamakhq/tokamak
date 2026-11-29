package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/infra/database/repository/guardrailrepo"
	"tokamak/core/internal/infra/database/transaction"
)

func guardrailRepo(t *testing.T) (*Harness, *guardrailrepo.Repository, int64, int64) {
	t.Helper()
	h := New(t)
	// The repository reads every guardrail column, so it runs at the newest
	// guardrail schema (the schema added allow_unscreened_voice).
	h.MigrateTo(t, baselineVersion)
	owner := seedUser(t, h, "guardrail-owner")
	org := seedOrg(t, h, "org_"+padID("guardrails"), "guardrails", &owner)
	other := seedOrg(t, h, "org_"+padID("guardrails-other"), "guardrails-other", &owner)
	h.Exec(t, `UPDATE organizations SET enabled_features = '{"guardrails": true}'::jsonb WHERE id = $1`, org)
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	db, err := gdb.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return h, guardrailrepo.NewRepository(transaction.NewDatabase(gdb)), org, other
}

// The repository keeps one default, versions every write with optimistic
// concurrency, binds keys, isolates organizations and summarizes events.
func Test000134_GuardrailRepository(t *testing.T) {
	h, repo, org, other := guardrailRepo(t)
	ctx := context.Background()
	o := uint(org)

	p := guardrail.Policy{PublicID: "grd_first", OrganizationID: o, Name: "first", Enabled: true, IsDefault: true,
		Rules:     []guardrail.Rule{{ID: "secrets", Type: guardrail.RuleSecrets, Stage: guardrail.StageBoth, Action: guardrail.ActionMask, Enabled: true}},
		CreatedBy: "a@x", UpdatedBy: "a@x"}
	require.NoError(t, repo.CreatePolicy(ctx, &p))
	q := p
	q.PublicID, q.Name, q.ID = "grd_second", "second", 0
	require.NoError(t, repo.CreatePolicy(ctx, &q))
	got, err := repo.GetPolicy(ctx, o, "grd_first")
	require.NoError(t, err)
	require.False(t, got.IsDefault, "creating a second default demotes the first")
	require.Len(t, got.Rules, 1)

	dup := p
	dup.PublicID = "grd_dup"
	require.ErrorIs(t, repo.CreatePolicy(ctx, &dup), guardrail.ErrInvalid)

	upd := *got
	upd.Version, upd.Description, upd.UpdatedBy = 2, "changed", "b@x"
	require.NoError(t, repo.UpdatePolicy(ctx, &upd, 1, "edit"))
	stale := upd
	stale.Version = 2
	require.ErrorIs(t, repo.UpdatePolicy(ctx, &stale, 1, "stale"), guardrail.ErrConflict)
	hist, err := repo.History(ctx, o, "grd_first")
	require.NoError(t, err)
	require.Len(t, hist, 2)
	require.Equal(t, 2, hist[0].Version)
	require.Equal(t, "edit", hist[0].ChangeNote)

	require.NoError(t, repo.SetDefault(ctx, o, "grd_first", "c@x"))
	pols, err := repo.ListPolicies(ctx, o)
	require.NoError(t, err)
	require.Equal(t, "grd_first", pols[0].PublicID)
	require.True(t, pols[0].IsDefault)
	require.ErrorIs(t, repo.SetDefault(ctx, uint(other), "grd_first", "c@x"), guardrail.ErrNotFound, "another org cannot touch it")

	require.NoError(t, repo.Bind(ctx, o, "key-1", "ci-agent", "grd_second", "a@x"))
	require.NoError(t, repo.Bind(ctx, o, "key-1", "ci-agent", "grd_first", "a@x"), "rebinding replaces")
	require.ErrorIs(t, repo.Bind(ctx, uint(other), "key-2", "x", "grd_first", "a@x"), guardrail.ErrNotFound)
	binds, err := repo.ListBindings(ctx, o)
	require.NoError(t, err)
	require.Len(t, binds, 1)
	require.Equal(t, "grd_first", binds[0].PolicyID)

	st, err := repo.GetSettings(ctx, o)
	require.NoError(t, err)
	require.Nil(t, st)
	s := guardrail.DefaultSettings()
	s.FailMode, s.RetentionDays, s.UpdatedBy = guardrail.FailClosed, 7, "a@x"
	require.NoError(t, repo.SaveSettings(ctx, o, s))
	st, err = repo.GetSettings(ctx, o)
	require.NoError(t, err)
	require.Equal(t, guardrail.FailClosed, st.FailMode)

	require.NoError(t, repo.SavePlatform(ctx, guardrail.PlatformSettings{Enforcement: guardrail.EnforcementFlagOnly, UpdatedBy: "ops"}))
	ps, err := repo.GetPlatform(ctx)
	require.NoError(t, err)
	require.Equal(t, guardrail.EnforcementFlagOnly, ps.Enforcement)

	now := time.Now().UTC()
	evs := []guardrail.Event{
		{PublicID: "gre_1", OrganizationID: o, PolicyID: p.ID, PolicyName: "first", PolicyVersion: 2, RuleID: "secrets", RuleType: "secrets",
			Entity: "aws-access-token", Stage: "input", Action: "mask", MatchCount: 1, Route: "/v1/messages", CreatedAt: now},
		{PublicID: "gre_2", OrganizationID: o, PolicyID: p.ID, PolicyName: "first", RuleID: "pii", RuleType: "pii", Entity: "credit_card",
			Stage: "input", Action: "block", MatchCount: 1, Route: "/v1/chat/completions", ExecutionID: "exe_1", CreatedAt: now},
		{PublicID: "gre_old", OrganizationID: o, RuleID: "pii", RuleType: "pii", Entity: "email", Stage: "output", Action: "flag",
			MatchCount: 1, Route: "/v1/responses", CreatedAt: now.AddDate(0, 0, -10)},
		{PublicID: "gre_other", OrganizationID: uint(other), RuleID: "pii", RuleType: "pii", Entity: "email", Stage: "input",
			Action: "flag", MatchCount: 1, Route: "/v1/messages", CreatedAt: now},
	}
	require.NoError(t, repo.InsertEvents(ctx, evs))
	require.NoError(t, repo.InsertEvents(ctx, evs[:1]), "duplicate public ids are ignored")
	list, err := repo.ListEvents(ctx, o, guardrail.EventFilter{Days: 7, Limit: 50})
	require.NoError(t, err)
	require.Len(t, list, 2, "window and organization filter")
	list, err = repo.ListEvents(ctx, o, guardrail.EventFilter{Days: 30, Limit: 50, Action: "block"})
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.NoError(t, repo.MarkFalsePositive(ctx, o, "gre_1", "a@x", true))
	require.ErrorIs(t, repo.MarkFalsePositive(ctx, uint(other), "gre_1", "a@x", true), guardrail.ErrNotFound)
	stats, err := repo.Stats(ctx, o, 7)
	require.NoError(t, err)
	require.EqualValues(t, 2, stats.Total)
	require.EqualValues(t, 1, stats.BlockedReqs)
	require.EqualValues(t, 1, stats.FalsePositives)
	require.Len(t, stats.Daily, 7)
	require.EqualValues(t, 2, stats.PerPolicy["grd_first"])

	sums, err := repo.OrgSummaries(ctx, 7)
	require.NoError(t, err)
	var mine *guardrail.OrgSummary
	for i := range sums {
		if sums[i].OrganizationID == o {
			mine = &sums[i]
		}
	}
	require.NotNil(t, mine)
	require.Equal(t, "first", mine.DefaultPolicy)
	require.Equal(t, 1, mine.BoundKeys)
	require.EqualValues(t, 1, mine.ByAction["block"])
	require.Equal(t, guardrail.FailClosed, mine.FailMode)

	// retention: org has 7 days → the 10-day-old event goes; the other org keeps its fresh event
	n, err := repo.PurgeEvents(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.EqualValues(t, 3, h.QueryInt(t, `SELECT count(*) FROM guardrail_events`))

	require.NoError(t, repo.DeletePolicy(ctx, o, "grd_first"))
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM guardrail_key_bindings`), "bindings go with the policy")
}
