package migrationtest

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The two roles the boundary is made of. They are cluster-global objects, so the
// helper below drops whatever a previous run left behind before creating them.
const (
	boundaryOwnerRole   = "tokamak_test_usage_maint"
	boundaryRuntimeRole = "tokamak_test_runtime"
	boundaryRuntimePw   = "tokamak_test_runtime_pw"
)

// Test000080_TheMergeProcedureDoesTheWholeFold.
//
// The procedure has to be the merge, not a slice of it: it re-points the base
// rows, folds the buckets that collide, removes the folded sources and moves the
// rest. The schema's deferred conservation check is what proves the fold balanced, so
// a procedure that got any half of it wrong fails this test at COMMIT rather than
// in an assertion — which is the point of having written the check first.
func Test000080_TheMergeProcedureDoesTheWholeFold(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	seedMergeableUsage(t, h)

	touched := h.QueryInt(t, fmt.Sprintf(
		`SELECT %s.merge_legacy_user_usage('11', '22')`, SchemaName))
	require.Equal(t, int64(3), touched,
		"token_usage and both rollups all had rows to move")

	require.Equal(t, int64(0), h.QueryInt(t,
		`SELECT count(*) FROM token_usage WHERE user_id = '11'`))
	require.Equal(t, int64(0), h.QueryInt(t,
		`SELECT count(*) FROM token_usage_5min WHERE user_id = '11'`))
	require.Equal(t, int64(0), h.QueryInt(t,
		`SELECT count(*) FROM token_usage_daily WHERE user_id = '11'`))

	// Conservation, read off the aggregate rather than off the fold log: the
	// surviving account now holds both accounts' totals, in one bucket.
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT count(*) FROM token_usage_5min WHERE user_id = '22'`))
	require.Equal(t, int64(30), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_5min WHERE user_id = '22'`))
	require.Equal(t, int64(2), h.QueryInt(t,
		`SELECT request_count FROM token_usage_5min WHERE user_id = '22'`))
	require.Equal(t, "0.300000000000", queryString(t, h.DB,
		`SELECT estimated_cost_usd::text FROM token_usage_5min WHERE user_id = '22'`))
	require.Equal(t, int64(30), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_daily WHERE user_id = '22'`))

	// Both halves of both folds are in the audit trail.
	require.Equal(t, int64(4), h.QueryInt(t,
		`SELECT count(*) FROM token_usage_rollup_folds`))
}

// Test000080_TheProcedureRefusesAMergeIntoItself.
func Test000080_TheProcedureRefusesAMergeIntoItself(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	h.ExecExpectError(t,
		fmt.Sprintf(`SELECT %s.merge_legacy_user_usage('7', '7')`, SchemaName),
		"a merge moves history BETWEEN accounts")
}

// Test000080_TheDeclarationNoLongerLeaksPastTheProcedure.
//
// legacy_merge.go used to issue `SET LOCAL tokamak.usage_maintenance = 'on'` in
// its own transaction, which left the window open for everything the merge did
// afterwards — the audit-log re-point and the soft-delete. The declaration is now
// a function attribute, so it is restored on every exit path.
func Test000080_TheDeclarationNoLongerLeaksPastTheProcedure(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	seedMergeableUsage(t, h)

	var after string
	err := h.DB.QueryRow(fmt.Sprintf(`
		WITH merged AS (SELECT %s.merge_legacy_user_usage('11', '22'))
		SELECT COALESCE(current_setting('tokamak.usage_maintenance', true), '(unset)')
		  FROM merged`, SchemaName)).Scan(&after)
	require.NoError(t, err)
	require.NotEqual(t, "on", after,
		"the window must close with the procedure, not with the transaction")
}

// Test000080_BoundaryIsReportedNotInstalledBeforeTheDBAStep.
//
// The migration cannot install the boundary — it runs as the application role and
// cannot create a role it is not allowed to become. What it CAN do is say so, and
// a deploy gate that reads `installed` gets `false` until a human has acted.
func Test000080_BoundaryIsReportedNotInstalledBeforeTheDBAStep(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed()`, SchemaName)),
		"a single-role deployment has no boundary and must not claim one")

	checks := boundaryChecks(t, h.DB, "")
	require.True(t, checks["merge_procedure_installed"],
		"the procedure itself ships in the migration")
	require.False(t, checks["runtime_is_not_the_owner"],
		"in a single-role deployment the migration role owns the procedure")
	require.True(t, checks["hot_path_intact"])
}

// Test000080_TheBoundaryHoldsAgainstTheRuntimeRole.
//
// THIS IS THE RELEASE BLOCKER'S TEST, and it runs on a real connection
// authenticated as the runtime role — not on a SET ROLE, which would prove
// nothing about assumability because SET ROLE is checked against session_user.
//
// What it asserts, in the order it matters:
//
//  1. the runtime CANNOT perform any maintenance verb, with or without the flag;
//  2. setting the flag grants it nothing — the predicate is false in its session;
//  3. the hot path still works: insert usage, watch both rollups be derived,
//     seal a settlement;
//  4. the merge still works, through the procedure, executed BY the runtime.
func Test000080_TheBoundaryHoldsAgainstTheRuntimeRole(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	runtimeDB := installBoundary(t, h)
	seedMergeableUsage(t, h)

	q := func(s string) string { return strings.ReplaceAll(s, "{{S}}", SchemaName) }

	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))

	// ── 1 + 2. The verbs, with the flag set. Every one of these is a statement
	// the bearer-flag version of the guard would have permitted.
	for _, tc := range []struct{ name, stmt string }{
		{"re-point a rollup bucket's owner",
			`UPDATE {{S}}.token_usage_5min SET user_id = '99' WHERE user_id = '11'`},
		{"delete a rollup bucket",
			`DELETE FROM {{S}}.token_usage_5min WHERE user_id = '11'`},
		{"delete a daily bucket",
			`DELETE FROM {{S}}.token_usage_daily WHERE user_id = '11'`},
		{"grow a bucket's totals",
			`UPDATE {{S}}.token_usage_5min SET total_tokens = total_tokens + 1000 WHERE user_id = '11'`},
		{"fabricate a fold record",
			`INSERT INTO {{S}}.token_usage_rollup_folds
			     (rollup_table, bucket_key, movement, user_id, d_prompt, d_completion,
			      d_total, d_requests, d_cost)
			 VALUES ('token_usage_5min', '{}'::jsonb, 'GROWTH', '11', 0, 0, 0, 0, 0)`},
		{"delete a usage row",
			`DELETE FROM {{S}}.token_usage WHERE user_id = '11'`},
	} {
		tx, err := runtimeDB.Begin()
		require.NoError(t, err)
		_, err = tx.Exec(`SET LOCAL tokamak.usage_maintenance = 'on'`)
		require.NoError(t, err, "the runtime can still SET the flag; that is not the boundary")
		_, err = tx.Exec(q(tc.stmt))
		_ = tx.Rollback()
		require.Error(t, err, "the runtime must not be able to %s", tc.name)
		require.Contains(t, err.Error(), "permission denied",
			"%s must be refused by PRIVILEGE, not by a trigger a role that owns the "+
				"table could drop", tc.name)
	}

	// The flag is set and means nothing: the predicate reads the OWNER, and the
	// runtime is not it.
	tx, err := runtimeDB.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(`SET LOCAL tokamak.usage_maintenance = 'on'`)
	require.NoError(t, err)
	var declared bool
	require.NoError(t, tx.QueryRow(q(`SELECT {{S}}.usage_maintenance_declared()`)).Scan(&declared))
	require.False(t, declared,
		"the declaration must be an owner-context proof, not a bearer flag")
	require.NoError(t, tx.Rollback())

	// And the guards are not replaceable by the party they constrain. TWO
	// independent refusals stand in the way now — the runtime does not own the
	// function, and it cannot create in the schema at all — and the schema-level
	// one answers first because it is checked first. Either message is a pass;
	// what would not be is a success.
	_, err = runtimeDB.Exec(q(`
		CREATE OR REPLACE FUNCTION {{S}}.usage_maintenance_declared() RETURNS boolean
		    LANGUAGE sql AS $$ SELECT true $$`))
	require.Error(t, err, "a guard the runtime can redefine is not a guard")
	require.Contains(t, err.Error(), "permission denied for schema")

	// And it cannot add an OVERLOAD of one either, which is the subtler route:
	// an overload the installer had not seen would be handed to the maintenance
	// owner and marked SECURITY DEFINER on the next install.
	_, err = runtimeDB.Exec(q(`
		CREATE FUNCTION {{S}}.correct_token_usage_rollups(probe text) RETURNS void
		    LANGUAGE sql AS $$ SELECT NULL::void $$`))
	require.Error(t, err, "an overload of a guard is a guard the runtime wrote")

	// ── 3. The hot path. This is the half a boundary drawn one verb too wide
	// would have broken, and it would have been found by an outage.
	// THE HOT PATH IS record_usage_batch NOW, not a bare INSERT.
	//
	// This used to insert into token_usage directly and assert the 5-minute
	// bucket appeared, because the AFTER INSERT triggers derived it. The schema
	// retired those triggers and the application took over the arithmetic — so a
	// bare insert produces no bucket, and the runtime cannot write one itself
	// because this boundary revokes exactly that. The procedure is what closes
	// the gap: owner-owned, EXECUTE granted to the runtime, no DML.
	_, err = runtimeDB.Exec(q(`
		SELECT {{S}}.record_usage_batch($1::jsonb)`),
		`[{"user_id":"22","model":"m","provider":"p","prompt_tokens":5,`+
			`"completion_tokens":5,"total_tokens":10,"estimated_cost_usd":"0.25",`+
			`"source":"proxy","created_at":"2026-03-01T00:02:00Z"}]`)
	require.NoError(t, err, "the runtime still records usage on the request path")
	require.Equal(t, int64(1), h.QueryInt(t, `
		SELECT count(*) FROM token_usage_5min
		 WHERE user_id = '22' AND bucket_time = TIMESTAMPTZ '2026-03-01 00:00:00+00'`),
		"the derivation runs as the OWNER now; the rollup must still be maintained")

	// AND THE RUNTIME STILL CANNOT REACH THE AGGREGATE ANY OTHER WAY. This is the
	// half that makes the grant above a boundary rather than a hole.
	_, err = runtimeDB.Exec(q(`
		UPDATE {{S}}.token_usage_5min SET total_tokens = total_tokens + 1000
		 WHERE user_id = '22'`))
	require.Error(t, err,
		"EXECUTE on the procedure must not carry DML on the tables it writes")

	// The settlement's one permitted UPDATE: the charge and the seal, together.
	_, err = runtimeDB.Exec(q(`
		UPDATE {{S}}.token_usage SET estimated_cost_usd = 0.25, settled_at = NULL
		 WHERE user_id = '22' AND settled_at IS NULL`))
	require.NoError(t, err, "the runtime still UPDATEs usage to seal a settlement")

	// ── 4. The merge, run BY the runtime, THROUGH the owner.
	var touched int64
	require.NoError(t, runtimeDB.QueryRow(
		q(`SELECT {{S}}.merge_legacy_user_usage('11', '22')`)).Scan(&touched))
	require.Equal(t, int64(3), touched)
	require.Equal(t, int64(0), h.QueryInt(t,
		`SELECT count(*) FROM token_usage_5min WHERE user_id = '11'`))
}

// Test000080_InstallRefusesAnOwnerTheRuntimeCanAssume.
//
// A runtime role that is a member of the owner installs a boundary it can SET
// ROLE straight through, and every privilege check would then pass while nothing
// was actually enforced. The installer refuses rather than producing a report
// that reads "installed".
func Test000080_InstallRefusesAnOwnerTheRuntimeCanAssume(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	requireRoleCreation(t, h)
	createBoundaryRoles(t, h)

	h.Exec(t, fmt.Sprintf(`GRANT %s TO %s`, boundaryOwnerRole, boundaryRuntimeRole))
	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
		"can SET ROLE to it")

	// AND A NOINHERIT MEMBERSHIP IS STILL A MEMBERSHIP. This is the case the
	// first version missed: it asked pg_has_role(..., 'USAGE'), which answers
	// "are the owner's privileges available WITHOUT SET ROLE" — false for a
	// NOINHERIT member. That member can still SET ROLE into the owner and
	// perform every maintenance write with the flag set, so the boundary would
	// have installed, verified, and protected nothing.
	h.Exec(t, fmt.Sprintf(`ALTER ROLE %s NOINHERIT`, boundaryRuntimeRole))
	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
		"can SET ROLE to it")
	h.Exec(t, fmt.Sprintf(`ALTER ROLE %s INHERIT`, boundaryRuntimeRole))
	h.Exec(t, fmt.Sprintf(`REVOKE %s FROM %s`, boundaryOwnerRole, boundaryRuntimeRole))

	// A SUPERUSER RUNTIME BYPASSES EVERY PRIVILEGE CHECK, so a boundary over one
	// would verify green and enforce nothing.
	h.Exec(t, fmt.Sprintf(`ALTER ROLE %s SUPERUSER`, boundaryRuntimeRole))
	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
		"SUPERUSER")
	h.Exec(t, fmt.Sprintf(`ALTER ROLE %s NOSUPERUSER`, boundaryRuntimeRole))

	// AND A RUNTIME THAT CAN CREATE ROLES CAN OFTEN GRANT ITSELF ONE.
	h.Exec(t, fmt.Sprintf(`ALTER ROLE %s CREATEROLE`, boundaryRuntimeRole))
	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
		"CREATEROLE")
	h.Exec(t, fmt.Sprintf(`ALTER ROLE %s NOCREATEROLE`, boundaryRuntimeRole))

	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryOwnerRole)),
		"cannot be the same role")

	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary('no_such_role_here', %s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole)),
		"does not exist")
}

// Test000080_AColumnGrantIsNotATableGrantAndIsRevokedAnyway.
//
// A privilege can be held at COLUMN level, and PostgreSQL keeps those grants in
// pg_attribute.attacl rather than in the table's ACL. Two consequences, and both
// were live before this: `REVOKE ALL ON TABLE` does not remove them, and
// has_table_privilege cannot see them — so a deployment that had ever narrowed
// the runtime's access with `GRANT UPDATE (user_id) ON token_usage_5min` would
// keep exactly the privilege this boundary exists to take away, while the report
// read clean.
//
// `user_id` is the column the merge moves, so this is not a hypothetical shape:
// it is the grant a thoughtful operator would write.
func Test000080_AColumnGrantIsNotATableGrantAndIsRevokedAnyway(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	requireRoleCreation(t, h)
	createBoundaryRoles(t, h)

	h.Exec(t, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`,
		SchemaName, boundaryRuntimeRole))

	// The state the installer has to cope with: a deployment that had already
	// narrowed the runtime to just the column the merge moves. `user_id` is not a
	// hypothetical shape — it is the grant a thoughtful operator would write.
	h.Exec(t, fmt.Sprintf(`REVOKE ALL ON TABLE %s.token_usage_5min FROM %s`,
		SchemaName, boundaryRuntimeRole))
	h.Exec(t, fmt.Sprintf(`GRANT UPDATE (user_id) ON %s.token_usage_5min TO %s`,
		SchemaName, boundaryRuntimeRole))

	// THE TRAP: the table-level view cannot see the grant, and it is real.
	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT has_table_privilege(%s, '%s.token_usage_5min', 'UPDATE')`,
		quoteLiteral(boundaryRuntimeRole), SchemaName)),
		"a column grant is invisible to has_table_privilege")
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT has_any_column_privilege(%s, '%s.token_usage_5min', 'UPDATE')`,
		quoteLiteral(boundaryRuntimeRole), SchemaName)),
		"…and visible to has_any_column_privilege, which is why the report uses it")

	h.Exec(t, fmt.Sprintf(`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)))

	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT has_any_column_privilege(%s, '%s.token_usage_5min', 'UPDATE')`,
		quoteLiteral(boundaryRuntimeRole), SchemaName)),
		"the installer must revoke column grants, not only the table ACL")
	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT has_any_column_privilege(%s, '%s.token_usage_rollup_folds', 'INSERT')`,
		quoteLiteral(boundaryRuntimeRole), SchemaName)))
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))

	// And the hot path survives the column sweep: token_usage's own columns were
	// walked too, and the table-level grants are re-applied after.
	for _, verb := range []string{"SELECT", "INSERT", "UPDATE"} {
		require.True(t, queryBool(t, h.DB, fmt.Sprintf(
			`SELECT has_table_privilege(%s, '%s.token_usage', %s)`,
			quoteLiteral(boundaryRuntimeRole), SchemaName, quoteLiteral(verb))),
			"token_usage must keep %s; a comma list here would answer ANY and hide "+
				"the loss of one of the three", verb)
	}

	// THE ONGOING PROTECTION, and the reason the report asks the column question
	// rather than the table one. A boundary is installed once and lives for
	// years; the grant that undoes it is the one somebody adds afterwards, in
	// good faith, to fix something. A table-level check would never see it.
	h.Exec(t, fmt.Sprintf(`GRANT UPDATE (user_id) ON %s.token_usage_5min TO %s`,
		SchemaName, boundaryRuntimeRole))
	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))),
		"a column grant added after installation must take the deploy gate false")
	checks := boundaryChecks(t, h.DB, boundaryRuntimeRole)
	// THE CHECK NAME HAS TO BE ONE THE REPORT ACTUALLY EMITS. A missing map key
	// reads as false in Go, so asserting on a name nothing emits makes this pass
	// no matter what the migration does — the assertion that was supposed to prove
	// "and it must be THAT check that fails" proved nothing at all.
	require.Contains(t, checks, "runtime_holds_no_maintenance",
		"the report must emit the maintenance check this assertion rests on")
	require.False(t, checks["runtime_holds_no_maintenance"],
		"and it must be THAT check that fails, not some other one")
}

// Test000080_InstallRefusesARouteThroughAnAssumableRole.
//
// The runtime itself passes every direct check and can still reach everything:
//
//	CREATE ROLE escalator SUPERUSER NOLOGIN;
//	GRANT escalator TO runtime WITH INHERIT FALSE, SET TRUE;
//
// `pg_has_role(runtime, escalator, 'USAGE')` is FALSE — nothing is inherited —
// and the runtime is not itself a superuser, so a check that looked only at the
// runtime's own attributes and its own privileges would install a boundary the
// runtime walks around with one SET ROLE.
//
// The first version of the sweep excluded superusers explicitly, on the
// reasoning that a superuser is somebody else's problem. It is not: a runtime
// that can BECOME one has a total bypass, and this sweep was the only thing that
// would have said so.
func Test000080_InstallRefusesARouteThroughAnAssumableRole(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	requireRoleCreation(t, h)
	createBoundaryRoles(t, h)
	h.Exec(t, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`,
		SchemaName, boundaryRuntimeRole))

	const escalator = "tokamak_test_escalator"
	drop := func() {
		_, _ = h.DB.Exec(`REASSIGN OWNED BY ` + escalator + ` TO CURRENT_USER`)
		_, _ = h.DB.Exec(`DROP OWNED BY ` + escalator + ` CASCADE`)
		_, _ = h.DB.Exec(`DROP ROLE IF EXISTS ` + escalator)
	}
	drop()
	t.Cleanup(drop)

	for _, tc := range []struct{ name, create, want string }{
		{"a superuser it can become", "SUPERUSER NOLOGIN", "SUPERUSER"},
		{"a role that can create roles", "CREATEROLE NOLOGIN", "CREATEROLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drop()
			h.Exec(t, fmt.Sprintf(`CREATE ROLE %s %s`, escalator, tc.create))
			// `WITH INHERIT FALSE, SET TRUE` is PostgreSQL 16's per-membership
			// form, and it is the shape that matters: nothing is inherited, so
			// pg_has_role(..., 'USAGE') is false, and SET ROLE still works. The
			// membership option takes precedence over the role's own rolinherit
			// from 16 on, so `ALTER ROLE ... NOINHERIT` is not equivalent.
			if _, err := h.DB.Exec(fmt.Sprintf(
				`GRANT %s TO %s WITH INHERIT FALSE, SET TRUE`,
				escalator, boundaryRuntimeRole)); err != nil {
				t.Skipf("per-membership INHERIT/SET options need PostgreSQL 16+: %v", err)
			}

			require.False(t, queryBool(t, h.DB, fmt.Sprintf(
				`SELECT pg_has_role(%s, %s, 'USAGE')`,
				quoteLiteral(boundaryRuntimeRole), quoteLiteral(escalator))),
				"precondition: nothing is INHERITED, which is what hid this")
			require.True(t, queryBool(t, h.DB, fmt.Sprintf(
				`SELECT pg_has_role(%s, %s, 'MEMBER')`,
				quoteLiteral(boundaryRuntimeRole), quoteLiteral(escalator))),
				"…and MEMBER is what sees it")

			h.ExecExpectError(t, fmt.Sprintf(
				`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
				SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
				"can SET ROLE into a role that still holds the maintenance")
			require.Contains(t,
				queryString(t, h.DB, fmt.Sprintf(
					`SELECT detail FROM %s.usage_maintenance_boundary(%s)
					  WHERE check_name = 'no_assumable_role_holds_maintenance'`,
					SchemaName, quoteLiteral(boundaryRuntimeRole))),
				tc.want, "and the report has to name what the assumable role holds")
		})
	}

	// A role it can become that holds NOTHING is not a problem. The check is
	// about capability, not about membership.
	drop()
	h.Exec(t, fmt.Sprintf(`CREATE ROLE %s NOLOGIN`, escalator))
	h.Exec(t, fmt.Sprintf(`GRANT %s TO %s`, escalator, boundaryRuntimeRole))
	h.Exec(t, fmt.Sprintf(`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)))
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))
}

// Test000080_InstallRefusesASchemaTheRuntimeCanWrite.
//
// Table ownership is undone by schema ownership: a schema's owner may DROP
// anything in it whoever owns the object. And CREATE on the schema is the
// escalation surface for both remaining routes — shadowing an unqualified
// reference inside a SECURITY DEFINER guard, and pre-creating an OVERLOAD of one
// that the installer would then hand to the maintenance owner and mark SECURITY
// DEFINER.
//
// Both are REFUSED rather than fixed. Taking the schema away from the runtime
// stops core's AUTO_MIGRATE from creating anything at all, which is a deployment
// decision with a blast radius far outside this boundary.
func Test000080_InstallRefusesASchemaTheRuntimeCanWrite(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	requireRoleCreation(t, h)
	createBoundaryRoles(t, h) // grants CREATE, as a self-migrating runtime holds

	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
		"holds CREATE on schema")

	h.Exec(t, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`,
		SchemaName, boundaryRuntimeRole))

	// And a runtime that OWNS the schema is refused even with CREATE revoked,
	// because ownership carries the right back.
	h.Exec(t, fmt.Sprintf(`ALTER SCHEMA %s OWNER TO %s`, SchemaName, boundaryRuntimeRole))
	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
		"OWNS schema")
	h.Exec(t, fmt.Sprintf(`ALTER SCHEMA %s OWNER TO CURRENT_USER`, SchemaName))
	h.Exec(t, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`,
		SchemaName, boundaryRuntimeRole))

	h.Exec(t, fmt.Sprintf(`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)))
}

// Test000080_InstallRefusesAGuardOverloadItDidNotWrite.
//
// The escalation: pre-create `correct_token_usage_rollups(text)`. Matched by
// NAME, the installer transfers it to the maintenance owner and marks it
// SECURITY DEFINER, leaving its default PUBLIC execute grant — and the runtime
// then calls its own code as the owner. Matched by SIGNATURE, it is a stranger
// wearing a guard's name, and the installer says so and stops.
func Test000080_InstallRefusesAGuardOverloadItDidNotWrite(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	requireRoleCreation(t, h)
	createBoundaryRoles(t, h)

	h.Exec(t, fmt.Sprintf(`
		CREATE FUNCTION %s.correct_token_usage_rollups(probe text) RETURNS void
		    LANGUAGE sql AS 'SELECT NULL::void'`, SchemaName))
	h.Exec(t, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`,
		SchemaName, boundaryRuntimeRole))

	h.ExecExpectError(t, fmt.Sprintf(
		`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)),
		"unexpected overloads of guard functions")

	// The report says the same thing, so a deploy gate sees it too.
	require.False(t, boundaryChecks(t, h.DB, boundaryRuntimeRole)["no_unexpected_guard_overloads"])

	h.Exec(t, fmt.Sprintf(`DROP FUNCTION %s.correct_token_usage_rollups(text)`, SchemaName))
	h.Exec(t, fmt.Sprintf(`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)))
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))
}

// Test000080_ADisabledOrDroppedGuardTriggerFailsTheGate.
//
// Every privilege check can read clean over a table whose triggers do not fire.
// `ALTER TABLE ... DISABLE TRIGGER` needs only table ownership, which the OWNER
// has — so this is not a hole the runtime can reach, it is the one an operator
// can open with one statement during an incident and then forget.
func Test000080_ADisabledOrDroppedGuardTriggerFailsTheGate(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	installBoundary(t, h)

	h.Exec(t, fmt.Sprintf(
		`ALTER TABLE %s.token_usage_5min DISABLE TRIGGER trg_token_usage_5min_no_delete`,
		SchemaName))
	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))
	require.False(t, boundaryChecks(t, h.DB, boundaryRuntimeRole)["usage_guard_triggers_intact"])

	// RE-ENABLING AS ORDINARY IS NOT ENOUGH, and that is the point of the
	// installer using ENABLE ALWAYS. An 'O' trigger stops firing under
	// `SET session_replication_role = 'replica'`, so an operator who disabled a
	// guard during an incident and put it back the obvious way would have left
	// the whole guard set switchable off by one session parameter.
	h.Exec(t, fmt.Sprintf(
		`ALTER TABLE %s.token_usage_5min ENABLE TRIGGER trg_token_usage_5min_no_delete`,
		SchemaName))
	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))),
		"a guard re-enabled as ORDINARY is still session_replication_role's to switch off")

	h.Exec(t, fmt.Sprintf(
		`ALTER TABLE %s.token_usage_5min ENABLE ALWAYS TRIGGER trg_token_usage_5min_no_delete`,
		SchemaName))
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))

	// A guard REBOUND to a harmless condition passes "a trigger of this name
	// using this function exists on this table" completely, while never running
	// on the verb it guards. This is why the expected event and timing are pinned
	// and a WHEN clause is refused.
	h.Exec(t, fmt.Sprintf(
		`DROP TRIGGER trg_token_usage_5min_no_delete ON %s.token_usage_5min`, SchemaName))
	h.Exec(t, fmt.Sprintf(`
		CREATE TRIGGER trg_token_usage_5min_no_delete
		    AFTER INSERT ON %s.token_usage_5min
		    FOR EACH ROW WHEN (false)
		    EXECUTE FUNCTION %s.token_usage_rollup_no_delete()`, SchemaName, SchemaName))
	require.False(t, boundaryChecks(t, h.DB, boundaryRuntimeRole)["usage_guard_triggers_intact"],
		"an AFTER INSERT WHEN (false) trigger of the right name and function is "+
			"not the guard it is impersonating")

	// And a DROPPED one is the same loss by the other verb — including when the
	// SAME guard function still has a trigger on the OTHER aggregate, which is
	// why the expected bindings are named per table rather than derived from
	// "does this function have a trigger somewhere".
	h.Exec(t, fmt.Sprintf(
		`DROP TRIGGER trg_token_usage_5min_no_delete ON %s.token_usage_5min`, SchemaName))
	require.True(t, h.QueryInt(t, `
		SELECT count(*) FROM pg_trigger
		 WHERE tgname = 'trg_token_usage_daily_no_delete'`) > 0,
		"precondition: the same guard function still guards the daily aggregate")
	require.False(t, boundaryChecks(t, h.DB, boundaryRuntimeRole)["usage_guard_triggers_intact"])
}

// Test000080_AnExtraTriggerOnTheUsageTablesFailsTheGate.
//
// A trigger needs only the table's TRIGGER privilege plus EXECUTE on the
// function — NOT CREATE on the schema — and PostgreSQL runs it with the
// privileges of whoever MODIFIES the table. So a trigger bound before the
// handoff, or through an inherited TRIGGER grant, executes inside the
// maintenance owner's context every time a definer writer touches the aggregate.
// Revoking EXECUTE afterwards does not detach it.
func Test000080_AnExtraTriggerOnTheUsageTablesFailsTheGate(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	installBoundary(t, h)

	h.Exec(t, fmt.Sprintf(`
		CREATE FUNCTION %s.d2_probe_trigger() RETURNS trigger
		    LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'`, SchemaName))
	h.Exec(t, fmt.Sprintf(`
		CREATE TRIGGER d2_probe AFTER INSERT ON %s.token_usage_5min
		    FOR EACH ROW EXECUTE FUNCTION %s.d2_probe_trigger()`, SchemaName, SchemaName))

	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))
	require.False(t, boundaryChecks(t, h.DB, boundaryRuntimeRole)["no_unexpected_usage_triggers"],
		"a trigger nobody expected on a protected table runs as the owner")

	h.Exec(t, fmt.Sprintf(`DROP TRIGGER d2_probe ON %s.token_usage_5min`, SchemaName))
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))
}

// Test000080_AnAllowedTriggerNameCallingAnotherFunctionFailsTheGate: the schema's
// own non-guard triggers on token_usage (workload run linking, the label bound)
// are allowed by trigger name AND by the function they call. A trigger that
// borrows one of those names but runs different code is still unexpected.
func Test000080_AnAllowedTriggerNameCallingAnotherFunctionFailsTheGate(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	installBoundary(t, h)
	require.True(t, boundaryChecks(t, h.DB, boundaryRuntimeRole)["no_unexpected_usage_triggers"],
		"the schema's own triggers are expected on token_usage")

	h.Exec(t, fmt.Sprintf(`
		CREATE FUNCTION %s.lookalike_trigger() RETURNS trigger
		    LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'`, SchemaName))
	h.Exec(t, fmt.Sprintf(`DROP TRIGGER token_usage_link_run ON %s.token_usage`, SchemaName))
	h.Exec(t, fmt.Sprintf(`
		CREATE TRIGGER token_usage_link_run AFTER INSERT ON %s.token_usage
		    FOR EACH ROW EXECUTE FUNCTION %s.lookalike_trigger()`, SchemaName, SchemaName))

	require.False(t, boundaryChecks(t, h.DB, boundaryRuntimeRole)["no_unexpected_usage_triggers"],
		"an allowed trigger name does not excuse a different function")
}

// Test000080_TheTriggerInventoryMatchesTheCatalog.
//
// The expected tgtype bitmasks are written by hand next to a decoded comment.
// This is what stops an arithmetic slip there from silently weakening the gate
// into "any trigger of this name will do".
func Test000080_TheTriggerInventoryMatchesTheCatalog(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	mismatched := h.QueryInt(t, fmt.Sprintf(`
		SELECT count(*)
		  FROM unnest(%s.usage_maintenance_guard_triggers()) AS e(binding)
		  JOIN pg_class c ON c.relname = split_part(e.binding, ':', 1)
		  JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = $1
		  JOIN pg_trigger t ON t.tgrelid = c.oid AND t.tgname = split_part(e.binding, ':', 2)
		 WHERE t.tgtype <> split_part(e.binding, ':', 4)::int2`, SchemaName), SchemaName)
	require.Equal(t, int64(0), mismatched,
		"every expected tgtype must match what 000025/000045/000066 actually created")

	// And every expected binding resolves — a typo in a table or trigger name
	// would otherwise make the check vacuously true for that row.
	resolved := h.QueryInt(t, fmt.Sprintf(`
		SELECT count(*)
		  FROM unnest(%s.usage_maintenance_guard_triggers()) AS e(binding)
		  JOIN pg_class c ON c.relname = split_part(e.binding, ':', 1)
		  JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = $1
		  JOIN pg_trigger t ON t.tgrelid = c.oid AND t.tgname = split_part(e.binding, ':', 2)`,
		SchemaName), SchemaName)
	// DERIVED, NOT HARD-CODED. A literal count has to be edited every time the
	// inventory changes, and the edit that gets forgotten leaves the assertion
	// passing against the wrong number — or failing for a change that was correct,
	// which is what happened when the schema's retired rollup triggers came out of the
	// list. The inventory's own length is the number that matters.
	expected := h.QueryInt(t, fmt.Sprintf(
		`SELECT cardinality(%s.usage_maintenance_guard_triggers())`, SchemaName))
	require.Equal(t, expected, resolved,
		"every binding in the inventory must resolve to a trigger that exists")
}

// Test000080_AShadowedCatalogFunctionCannotReopenTheWindow.
//
// THE ATTACK, in full, because it is subtle and it defeats every privilege check
// in the report:
//
//	SET search_path = pg_temp, pg_catalog;
//	CREATE FUNCTION pg_temp.pg_get_userbyid(oid) RETURNS name AS $$ SELECT current_user $$;
//	SET LOCAL tokamak.usage_maintenance = 'on';
//	UPDATE llm_api.token_usage SET estimated_cost_usd = 0 WHERE ...;
//
// `usage_maintenance_owner()` is SECURITY INVOKER and calls `pg_get_userbyid`
// unqualified. `usage_maintenance_declared()` compares its answer to
// `current_user`. So a shadowed `pg_get_userbyid` makes the owner check answer
// "you", the declaration becomes true again, and the seal guard opens its
// ownership-only window — on a session that holds no maintenance privilege at
// all, because the window is about token_usage, which the runtime legitimately
// UPDATEs on the settlement path.
//
// PostgreSQL does not search pg_temp for FUNCTIONS implicitly, which is what
// makes this need an explicit `SET search_path` rather than being reachable by
// default. A temporary schema is writable by every session, so that is the only
// thing the attacker needs.
//
// The defence is a pinned `search_path = pg_catalog, pg_temp` on every guard,
// not only on the four that execute as the owner. This test asserts the pin is
// what does it, by mounting the shadow and watching it have no effect.
func Test000080_AShadowedCatalogFunctionCannotReopenTheWindow(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// One connection, so the temporary schema and the queries share a session.
	conn, err := h.DB.Conn(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	ctx := context.Background()

	_, err = conn.ExecContext(ctx, `SET search_path = pg_temp, `+SchemaName+`, pg_catalog`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `
		CREATE FUNCTION pg_temp.pg_get_userbyid(oid) RETURNS name
		    LANGUAGE sql AS 'SELECT current_user'`)
	require.NoError(t, err, "the attacker's half must succeed; pg_temp is writable by anyone")

	// WHETHER THE SHADOW IS REACHABLE AT ALL depends on function-resolution
	// rules that vary with the call site — and that is exactly why the defence
	// is a pin rather than an argument about reachability. The pin makes the
	// question moot, so this test asserts the pin and the OUTCOME, not the
	// intermediate behaviour of a resolver.
	_, err = conn.ExecContext(ctx, `SET LOCAL tokamak.usage_maintenance = 'on'`)
	require.NoError(t, err)

	var owner string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT `+SchemaName+`.usage_maintenance_owner()`).Scan(&owner))
	require.NotEqual(t, "unknown (OID=0)", owner)
	require.Equal(t, currentUser(t, h), owner,
		"the owner must come from the catalog, not from anything this session installed")

	// The load-bearing assertion: every guard carries the pinned path, so none of
	// them resolves an unqualified call through a caller-controlled search_path.
	unpinned := h.QueryInt(t, fmt.Sprintf(`
		SELECT count(*)
		  FROM unnest(%s.usage_maintenance_guard_functions()) AS g(sig)
		  JOIN pg_proc p ON p.oid = %s.usage_maintenance_guard_oid(g.sig)
		 WHERE p.proconfig IS NULL
		    OR NOT 'search_path=pg_catalog, pg_temp' = ANY (p.proconfig)`,
		SchemaName, SchemaName))
	require.Equal(t, int64(0), unpinned,
		"a guard without a pinned search_path resolves its unqualified pg_catalog "+
			"calls through whatever the caller set")
}

// Test000080_EnableAlwaysDoesNotDisarmTheDeferredConstraintTrigger.
//
// `ENABLE ALWAYS` is applied to all thirteen guards, including
// trg_token_usage_rollup_fold_conserves, which is a DEFERRABLE INITIALLY
// DEFERRED CONSTRAINT trigger. Two things had to be checked rather than assumed:
// that the ALTER leaves it a constraint trigger with its deferral intact, and
// that it still REFUSES a fold that does not conserve. A guard that survives as
// a catalog row and stops enforcing is the worst outcome available here, because
// the report would read green either way.
func Test000080_EnableAlwaysDoesNotDisarmTheDeferredConstraintTrigger(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	installBoundary(t, h)

	var enabled string
	var isConstraint, deferrable, initDeferred bool
	require.NoError(t, h.DB.QueryRow(`
		SELECT t.tgenabled, t.tgconstraint <> 0, t.tgdeferrable, t.tginitdeferred
		  FROM pg_trigger t
		  JOIN pg_class c ON c.oid = t.tgrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND t.tgname = 'trg_token_usage_rollup_fold_conserves'`,
		SchemaName).Scan(&enabled, &isConstraint, &deferrable, &initDeferred))
	require.Equal(t, "A", enabled, "the installer must have made it ALWAYS")
	require.True(t, isConstraint, "and it must still be a CONSTRAINT trigger")
	require.True(t, deferrable && initDeferred, "with its deferral intact")

	// And it still ENFORCES. A REMOVAL with no matching GROWTH is the shape the
	// conservation check exists to refuse, and it must be refused at COMMIT.
	h.ExecTxExpectError(t, "a fold must CONSERVE",
		S(fmt.Sprintf(`SET LOCAL search_path TO %s`, SchemaName)),
		S(fmt.Sprintf(`
			INSERT INTO %s.token_usage_rollup_folds
			    (rollup_table, bucket_key, movement, user_id,
			     d_prompt, d_completion, d_total, d_requests, d_cost)
			VALUES ('token_usage_5min', '{"period":"x"}'::jsonb, 'REMOVAL', '11',
			        1, 1, 2, 1, 0.5)`, SchemaName)))
}

// Test000080_InstalledThenUninstalledConvergesWithNeverInstalled.
//

// Test000080_UninstallGivesTheUsageRecordBack.
//
// Core migrates itself on boot, and once the four usage tables belong to the
// maintenance owner an ALTER TABLE from the runtime role fails. The way back has
// to exist and has to be auditable, or the first migration that touches
// token_usage after activation gets an improvised one.
func Test000080_UninstallGivesTheUsageRecordBack(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	runtimeDB := installBoundary(t, h)

	_, err := runtimeDB.Exec(fmt.Sprintf(
		`ALTER TABLE %s.token_usage ADD COLUMN d2_probe integer`, SchemaName))
	require.Error(t, err, "the boundary is what makes this fail")

	h.Exec(t, fmt.Sprintf(`SELECT %s.uninstall_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)))
	require.False(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))))

	_, err = runtimeDB.Exec(fmt.Sprintf(
		`ALTER TABLE %s.token_usage ADD COLUMN d2_probe integer`, SchemaName))
	require.NoError(t, err, "the migration window needs the runtime to own the table again")

	h.Exec(t, fmt.Sprintf(`ALTER TABLE %s.token_usage DROP COLUMN d2_probe`, SchemaName))
	// The uninstaller GRANTED CREATE back — it has to, because ALTER … OWNER TO
	// needs the incoming owner to hold it — so closing the window means taking it
	// away again. The installer refuses while it is held and names this command.
	h.Exec(t, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`,
		SchemaName, boundaryRuntimeRole))
	h.Exec(t, fmt.Sprintf(`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)))
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(
		`SELECT %s.usage_maintenance_boundary_installed(%s)`,
		SchemaName, quoteLiteral(boundaryRuntimeRole))),
		"and re-installing it has to be the same one call")
}

// ── helpers ────────────────────────────────────────────────────────────────

// seedMergeableUsage writes two accounts whose 5-minute and daily buckets
// collide, so a merge has something to fold rather than only something to move.
func seedMergeableUsage(t *testing.T, h *Harness) {
	t.Helper()
	for _, user := range []string{"11", "22"} {
		h.Exec(t, `
			INSERT INTO token_usage
			    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
			     estimated_cost_usd, execution_id, source, created_at)
			VALUES ($1, 'm', 'p', 10, 5, 15, 0.15, gen_random_uuid(), 'proxy',
			        TIMESTAMPTZ '2026-02-01 09:01:00+00')`, user)
	}
	// The buckets no longer arrive with the rows. The schema retired
	// the AFTER INSERT rollup triggers and the Go batch writer maintains the
	// aggregates instead, so a raw seed produces no bucket at all — this assertion
	// used to read 2 because the triggers existed when it was written, and reads 0
	// now. DeriveRollups does what those triggers did, under the declaration the
	// rollup guard requires.
	h.DeriveRollups(t)
	require.Equal(t, int64(2), h.QueryInt(t, `SELECT count(*) FROM token_usage_5min`),
		"one bucket per owner, derived the way the batch writer derives them; "+
			"the merge folds them")
}

// requireRoleCreation skips when the test DSN cannot create roles. Role creation
// is a cluster privilege, and a developer pointed at a database they only own is
// a legitimate configuration rather than a failure.
func requireRoleCreation(t *testing.T, h *Harness) {
	t.Helper()
	var can bool
	err := h.DB.QueryRow(`
		SELECT rolsuper OR rolcreaterole FROM pg_roles WHERE rolname = current_user`).Scan(&can)
	if err != nil || !can {
		t.Skipf("%s connects as a role that cannot CREATE ROLE; "+
			"the permission boundary needs two real roles", DSNEnv)
	}
}

func createBoundaryRoles(t *testing.T, h *Harness) {
	t.Helper()
	drop := func() {
		for _, r := range []string{boundaryRuntimeRole, boundaryOwnerRole} {
			_, _ = h.DB.Exec(fmt.Sprintf(`REASSIGN OWNED BY %s TO CURRENT_USER`, r))
			_, _ = h.DB.Exec(fmt.Sprintf(`DROP OWNED BY %s CASCADE`, r))
			_, _ = h.DB.Exec(fmt.Sprintf(`DROP ROLE IF EXISTS %s`, r))
		}
	}
	drop()
	t.Cleanup(drop)

	h.Exec(t, fmt.Sprintf(`CREATE ROLE %s NOLOGIN`, boundaryOwnerRole))
	h.Exec(t, fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD %s`,
		boundaryRuntimeRole, quoteLiteral(boundaryRuntimePw)))
	// CREATE on the schema, not just USAGE: core migrates itself on boot, so the
	// runtime role in a real deployment holds DDL rights here. Granting less would
	// make the "a guard the runtime can redefine is not a guard" assertion pass for
	// the wrong reason — schema permission rather than function ownership.
	h.Exec(t, fmt.Sprintf(`GRANT USAGE, CREATE ON SCHEMA %s TO %s`,
		SchemaName, boundaryRuntimeRole))
	h.Exec(t, fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, SchemaName, boundaryOwnerRole))
	// The maintenance owner owns the usage procedures, and record_usage_batch also
	// reads the workload tables (runs, executions) that 000099 added, so in a real
	// deployment the owner is a role that can reach them. It is the RUNTIME's
	// access that the boundary takes away, and that is what these tests assert.
	h.Exec(t, fmt.Sprintf(`GRANT ALL ON ALL TABLES IN SCHEMA %s TO %s`, SchemaName, boundaryOwnerRole))
	// What the runtime role would hold in a deployment that has not drawn the
	// boundary yet: everything. The installer is what takes the maintenance half
	// of it away, so starting from less would test a weaker claim.
	h.Exec(t, fmt.Sprintf(`GRANT ALL ON ALL TABLES IN SCHEMA %s TO %s`,
		SchemaName, boundaryRuntimeRole))
	h.Exec(t, fmt.Sprintf(`GRANT ALL ON ALL SEQUENCES IN SCHEMA %s TO %s`,
		SchemaName, boundaryRuntimeRole))
}

// installBoundary creates the two roles, runs the DBA step and returns a
// connection authenticated AS the runtime role.
//
// A real login rather than SET ROLE: SET ROLE is authorized against session_user,
// so a superuser session that had dropped into the runtime role could climb back
// into the owner and the test would be asserting nothing about assumability.
func installBoundary(t *testing.T, h *Harness) *sql.DB {
	t.Helper()
	requireRoleCreation(t, h)
	createBoundaryRoles(t, h)
	// The DBA step, in the order the runbook gives it. CREATE on the schema goes
	// FIRST and the installer refuses without it: a runtime that can create in the
	// schema can shadow an unqualified reference inside a SECURITY DEFINER guard,
	// or pre-create an overload of one that the installer would then hand to the
	// owner. Taking it away is a deployment decision (core migrates itself on
	// boot), which is why the installer names it rather than doing it.
	h.Exec(t, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`,
		SchemaName, boundaryRuntimeRole))

	h.Exec(t, fmt.Sprintf(`SELECT %s.install_usage_maintenance_boundary(%s, %s)`,
		SchemaName, quoteLiteral(boundaryOwnerRole), quoteLiteral(boundaryRuntimeRole)))

	dsn, err := runtimeDSN(SkipIfNoDSN(t))
	if err != nil {
		t.Skipf("cannot derive a runtime-role DSN from %s: %v", DSNEnv, err)
	}
	bound, err := runtimeSearchPath(dsn)
	require.NoError(t, err)
	db, err := sql.Open("postgres", bound)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Skipf("cannot connect as %s (%v); the boundary test needs password auth",
			boundaryRuntimeRole, err)
	}
	return db
}

// runtimeDSN swaps the credentials in the test DSN for the runtime role's. Only
// the URL form is handled; a keyword DSN skips the test rather than being
// rewritten by hand.
func runtimeDSN(dsn string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil {
		return "", err
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return "", fmt.Errorf("%q is not a postgres:// URL", u.Scheme)
	}
	u.User = url.UserPassword(boundaryRuntimeRole, boundaryRuntimePw)
	return u.String(), nil
}

func runtimeSearchPath(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("options", `-c search_path="`+SchemaName+`",public`)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func boundaryChecks(t *testing.T, db *sql.DB, runtimeRole string) map[string]bool {
	t.Helper()
	arg := "NULL"
	if runtimeRole != "" {
		arg = quoteLiteral(runtimeRole)
	}
	rows, err := db.Query(fmt.Sprintf(
		`SELECT check_name, holds FROM %s.usage_maintenance_boundary(%s)`, SchemaName, arg))
	require.NoError(t, err)
	defer rows.Close()

	out := map[string]bool{}
	for rows.Next() {
		var name string
		var holds bool
		require.NoError(t, rows.Scan(&name, &holds))
		out[name] = holds
	}
	require.NoError(t, rows.Err())
	return out
}

func queryBool(t *testing.T, db *sql.DB, q string) bool {
	t.Helper()
	var b bool
	require.NoError(t, db.QueryRow(q).Scan(&b))
	return b
}

func queryString(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	var s string
	require.NoError(t, db.QueryRow(q).Scan(&s))
	return s
}

// quoteLiteral renders a Go string as a Postgres literal. The values here are all
// package constants, but building SQL by concatenation without one of these is a
// habit rather than a judgement about any particular call site.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// currentUser is the role the harness connects as.
func currentUser(t *testing.T, h *Harness) string {
	t.Helper()
	return queryString(t, h.DB, `SELECT current_user`)
}

// Test000080_TheMergeFoldMatchesTheFullRollupKey is the data-loss finding.
//
// the schema widened uk_token_usage_5min / uk_token_usage_daily to EIGHT columns,
// adding team_id and api_key_id. merge_legacy_user_usage folded on six.
//
// THE SHAPE THAT LOSES DATA is one destination row and two legacy rows that
// collide on the six matched columns but differ on the eighth. The procedure
// folds, deletes what it folded, then re-points whatever is left:
//
//	six-column fold — the destination matches BOTH legacy rows, `UPDATE … FROM`
//	applies exactly one of them, and the DELETE then removes BOTH as "already
//	folded". The other row's tokens and cost are gone. Nothing reports it.
//
//	eight-column fold — the destination matches its own legacy row and folds it;
//	the other has no counterpart, is not deleted, and is re-pointed to the
//	surviving user. Every token survives, which is what a MERGE means.
func Test000080_TheMergeFoldMatchesTheFullRollupKey(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	const bucket = `TIMESTAMPTZ '2026-04-01 00:00:00+00'`
	const keyA = "11111111-1111-4111-8111-111111111111"
	const keyB = "22222222-2222-4222-8222-222222222222"
	seed := func(user, key string, tokens int) {
		h.Exec(t, `
			INSERT INTO token_usage
			    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
			     estimated_cost_usd, execution_id, api_key_id, source, created_at)
			VALUES ($1, 'm', 'p', $3, 0, $3, 0.10, gen_random_uuid(), $2::uuid, 'proxy',
			        `+bucket+`)`, user, key, tokens)
	}
	// TWO legacy rows differing only by api key, and ONE destination — so a
	// six-column fold has two candidates for one target and deletes both.
	seed("legacy1", keyA, 10)
	seed("legacy1", keyB, 7)
	seed("surv1", keyA, 3)
	h.DeriveRollups(t)

	before := h.QueryInt(t, `
		SELECT COALESCE(SUM(total_tokens), 0) FROM token_usage_5min
		 WHERE user_id IN ('legacy1', 'surv1')`)
	require.Equal(t, int64(20), before, "the seed is 10 + 7 + 3")

	h.Exec(t, `SELECT merge_legacy_user_usage('legacy1', 'surv1')`)

	after := h.QueryInt(t, `
		SELECT COALESCE(SUM(total_tokens), 0) FROM token_usage_5min
		 WHERE user_id = 'surv1'`)
	require.Equal(t, before, after,
		"a merge MOVES usage and must not lose any: a fold matching on fewer "+
			"columns than the rollup's unique key sums one colliding row into the "+
			"destination and deletes the rest")
	require.Equal(t, int64(0), h.QueryInt(t, `
		SELECT count(*) FROM token_usage_5min WHERE user_id = 'legacy1'`),
		"and the legacy owner must be gone from the rollup entirely")
}
