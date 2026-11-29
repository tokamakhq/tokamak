package admin

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// legacyDuplicatePair represents a pre-Keycloak user matched with a JWT
// user by email. The "legacy" side covers any non-Keycloak auth provider
// the platform has shipped — historically GitHub OAuth, plus the
// short-lived `jan_legacy` issuer used during the IdP migration. The
// JWT side is the active Keycloak/Acme identity.
type legacyDuplicatePair struct {
	LegacyUserID         uint      `json:"legacy_user_id"`
	JWTUserID            uint      `json:"jwt_user_id"`
	Email                string    `json:"email"`
	LegacyUsername       *string   `json:"legacy_username"`
	LegacyGitHubUsername *string   `json:"legacy_github_username"`
	JWTUsername          *string   `json:"jwt_username"`
	LegacyAuthProvider   string    `json:"legacy_auth_provider"`
	LegacyCreatedAt      time.Time `json:"legacy_created_at"`
	JWTCreatedAt         time.Time `json:"jwt_created_at"`
}

// mergeDetail records the result of merging one duplicate pair.
type mergeDetail struct {
	LegacyUserID  uint   `json:"legacy_user_id"`
	JWTUserID     uint   `json:"jwt_user_id"`
	Email         string `json:"email"`
	TablesUpdated int    `json:"tables_updated"`
	Error         string `json:"error,omitempty"`
}

// detectQuery finds any user row whose `auth_provider` is one of the
// legacy IdPs ('github', 'jan_legacy') AND has a same-email twin on a
// non-legacy auth provider. Filtering on the provider list (rather
// than `!= 'github'` like the prior version) is what catches the
// Keycloak-migrated `jan_legacy` accounts seen in production dumps —
// the previous query missed them entirely because their twin was also
// non-`github`.
const legacyDetectQuery = `
	SELECT
		legacy.id              AS legacy_id,
		legacy.email           AS email,
		legacy.username        AS legacy_username,
		legacy.github_username AS legacy_github_username,
		legacy.auth_provider   AS legacy_auth_provider,
		legacy.created_at      AS legacy_created_at,
		jwt.id                 AS jwt_id,
		jwt.username           AS jwt_username,
		jwt.created_at         AS jwt_created_at
	FROM users legacy
	JOIN users jwt
		ON LOWER(legacy.email) = LOWER(jwt.email)
		AND legacy.id <> jwt.id
	WHERE legacy.auth_provider IN ('github', 'jan_legacy')
		AND jwt.auth_provider NOT IN ('github', 'jan_legacy')
		AND legacy.deleted_at IS NULL
		AND jwt.deleted_at IS NULL
	ORDER BY legacy.email
`

// GetLegacyDuplicates returns every legacy user (GitHub OAuth or
// jan_legacy) that has a matching active Keycloak/JWT user by email.
func (r *AdminRoute) GetLegacyDuplicates(c *gin.Context) {
	ctx := c.Request.Context()

	type row struct {
		LegacyID             uint
		Email                *string
		LegacyUsername       *string
		LegacyGitHubUsername *string
		LegacyAuthProvider   string
		LegacyCreatedAt      time.Time
		JWTID                uint
		JWTUsername          *string
		JWTCreatedAt         time.Time
	}

	var rows []row
	if err := r.db.WithContext(ctx).Raw(legacyDetectQuery).Scan(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query duplicates: " + err.Error()})
		return
	}

	duplicates := make([]legacyDuplicatePair, 0, len(rows))
	for _, r := range rows {
		email := ""
		if r.Email != nil {
			email = *r.Email
		}
		duplicates = append(duplicates, legacyDuplicatePair{
			LegacyUserID:         r.LegacyID,
			JWTUserID:            r.JWTID,
			Email:                email,
			LegacyUsername:       r.LegacyUsername,
			LegacyGitHubUsername: r.LegacyGitHubUsername,
			JWTUsername:          r.JWTUsername,
			LegacyAuthProvider:   r.LegacyAuthProvider,
			LegacyCreatedAt:      r.LegacyCreatedAt,
			JWTCreatedAt:         r.JWTCreatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"duplicates": duplicates,
		"total":      len(duplicates),
	})
}

// MergeLegacyUsers merges every detected legacy user into its matching
// JWT account in a single transactional pass per pair.
func (r *AdminRoute) MergeLegacyUsers(c *gin.Context) {
	ctx := c.Request.Context()

	type pair struct {
		LegacyID             uint
		Email                *string
		LegacyGitHubUsername *string
		JWTID                uint
	}

	var pairs []pair
	if err := r.db.WithContext(ctx).Raw(legacyDetectQuery).Scan(&pairs).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to detect duplicates: " + err.Error()})
		return
	}

	if len(pairs) == 0 {
		c.JSON(http.StatusOK, gin.H{"merged": 0, "failed": 0, "details": []mergeDetail{}})
		return
	}

	var details []mergeDetail
	merged := 0
	failed := 0

	for _, p := range pairs {
		email := ""
		if p.Email != nil {
			email = *p.Email
		}

		detail, err := r.mergeUserPair(ctx, p.LegacyID, p.JWTID, p.LegacyGitHubUsername)
		detail.Email = email
		if err != nil {
			detail.Error = err.Error()
			failed++
		} else {
			merged++
		}
		details = append(details, detail)
	}

	c.JSON(http.StatusOK, gin.H{
		"merged":  merged,
		"failed":  failed,
		"details": details,
	})
}

// mergeUserPair merges one legacy user into the JWT user within a
// single transaction. Order of operations:
//
//  1. Pre-step: delete legacy rows in uniqueness-constrained tables
//     where the JWT side already holds the equivalent row. The new
//     RBAC assignment table has a particularly tight unique index
//     (principal_kind, principal_id, role_id, scope_kind, scope_id),
//     so we treat every scope kind explicitly.
//
//  2. UPDATE every user-id-typed column from legacy → jwt across the
//     50+ tables in `llm_api`. Discovered via information_schema FK
//     + soft-FK queries on the post-216-cutover schema.
//
//  3. Soft-delete the legacy users row. The row stays in the table
//     so any FK that wasn't moved (e.g. a write that races the merge)
//     doesn't dangle, but it's filtered out by every read through the
//     standard `deleted_at IS NULL` GORM scope.
func (r *AdminRoute) mergeUserPair(ctx context.Context, legacyID, jwtID uint, legacyGHUsername *string) (mergeDetail, error) {
	detail := mergeDetail{
		LegacyUserID: legacyID,
		JWTUserID:    jwtID,
	}

	legacyStr := fmt.Sprintf("%d", legacyID)
	jwtStr := fmt.Sprintf("%d", jwtID)
	tablesUpdated := 0

	// Move the legacy user's auth-side RBAC grants onto the surviving user
	// BEFORE the business merge. The call is idempotent (a re-run moves
	// zero rows) and the target is the surviving account either way, so a
	// business-tx failure after a successful move leaves nothing wrong;
	// a move failure aborts the pair before any business rows change.
	if r.grantsReassigner != nil {
		if _, err := r.grantsReassigner.ReassignPrincipalGrants(ctx, legacyID, jwtID); err != nil {
			return detail, fmt.Errorf("reassign auth grants: %w", err)
		}
	}

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// ── 0. Copy the legacy github_username over if the JWT row
		// hasn't recorded one yet. The JWT row's value wins on conflict.
		if legacyGHUsername != nil && *legacyGHUsername != "" {
			res := tx.Exec(`
				UPDATE users SET github_username = ?
				WHERE id = ? AND (github_username IS NULL OR github_username = '')
			`, *legacyGHUsername, jwtID)
			if res.Error != nil {
				return fmt.Errorf("copy github_username: %w", res.Error)
			}
			if res.RowsAffected > 0 {
				tablesUpdated++
			}
		}

		// ── 1. Drop legacy rows in uniqueness-constrained tables where the
		// JWT side already has the equivalent. Each block is structured as
		// (table, conflict-key columns); the DELETE moves through all
		// pairs the duplicate would create. Doing this BEFORE the bulk
		// UPDATE avoids constraint violations.
		uniqueDedups := []struct {
			table         string
			userCol       string
			conflictWhere string // SQL fragment that joins legacy ↔ existing on the unique key
		}{
			{"organization_members", "user_id", "legacy.organization_id = existing.organization_id"},
		}
		for _, ud := range uniqueDedups {
			delSQL := fmt.Sprintf(`
				DELETE FROM %s AS legacy
				 USING %s AS existing
				 WHERE legacy.%s = ? AND existing.%s = ?
				   AND %s
			`, ud.table, ud.table, ud.userCol, ud.userCol, ud.conflictWhere)
			if err := tx.Exec(delSQL, legacyID, jwtID).Error; err != nil {
				return fmt.Errorf("dedup %s: %w", ud.table, err)
			}
		}

		// Core's rbac_assignments table was dropped in the schema —
		// the auth service is the single RBAC store. Re-pointing the
		// legacy user's auth-side role assignments is an auth-service
		// concern outside this core-local merge.

		// ── 2. Bulk-UPDATE every user-id-typed column. The list mirrors
		// the FK + soft-FK discovery against information_schema in the
		// post-216 schema. Each row is (table, column) and gets a
		// straight UPDATE … SET col = ? WHERE col = ?. Splitting
		// integer columns from varchar/text columns matters because
		// some legacy text columns (token_usage.user_id,
		// audit_logs.admin_user_id) need string comparisons; the bulk
		// list below covers the integer side.
		intUpdates := []struct {
			table  string
			column string
		}{
			{"api_keys", "user_id"},
			{"domain_mappings", "created_by_user_id"},
			{"invite_requests", "created_by"},
			{"organization_members", "user_id"},
			{"refresh_tokens", "user_id"},
		}

		for _, u := range intUpdates {
			sql := fmt.Sprintf(`UPDATE %s SET %s = ? WHERE %s = ?`, u.table, u.column, u.column)
			res := tx.Exec(sql, jwtID, legacyID)
			if res.Error != nil {
				return fmt.Errorf("update %s.%s: %w", u.table, u.column, res.Error)
			}
			if res.RowsAffected > 0 {
				tablesUpdated++
			}
		}

		// ── 3. Varchar / text columns where user_id is stored as a
		// stringified uint. request_archives / audit_logs pre-date the
		// canonical bigint user_id and were never migrated. Values are
		// embedded directly because GORM/pgx has known encoding issues
		// passing Go strings as text params.
		//
		// `token_usage` USED to be in this list. It is not any more, and
		// neither are the two rollups below: they are the usage record, and
		// the schema moves every write to them inside a SECURITY
		// DEFINER procedure owned by a role this process cannot assume. See
		// §4.
		simpleVarcharUpdates := []struct {
			table  string
			column string
		}{
			{"request_archives", "user_id"},
		}
		for _, u := range simpleVarcharUpdates {
			sql := fmt.Sprintf(`UPDATE %s SET %s = '%s' WHERE %s = '%s'`, u.table, u.column, jwtStr, u.column, legacyStr)
			res := tx.Exec(sql)
			if res.Error != nil {
				return fmt.Errorf("update %s.%s: %w", u.table, u.column, res.Error)
			}
			if res.RowsAffected > 0 {
				tablesUpdated++
			}
		}

		resAudit := tx.Exec(fmt.Sprintf(`UPDATE audit_logs SET admin_user_id = '%s' WHERE admin_user_id = '%s'`, jwtStr, legacyStr))
		if resAudit.Error != nil {
			return fmt.Errorf("update audit_logs: %w", resAudit.Error)
		}
		if resAudit.RowsAffected > 0 {
			tablesUpdated++
		}

		// ── 4. The usage record. token_usage and both rollups are moved by
		// `merge_legacy_user_usage`, a SECURITY DEFINER procedure installed by
		// the schema and owned — after the deployment step in
		// docs/reference/billing-activation-runbook.md — by a role this process
		// cannot assume.
		//
		// This route no longer issues that SQL, and that is the whole point.
		// the schema made the usage aggregates a financial record guarded by
		// triggers that open on a transaction-local declaration, and recorded
		// its own release blocker: the declaration was a BEARER FLAG. Any
		// session holding these credentials could set it, and the guards, their
		// conservation log and the tables were all owned by the same role — so
		// the guards constrained mistakes and not an actor. Now the declaration
		// is an attribute of the procedure, the procedure belongs to the
		// maintenance owner, and the runtime holds no DML on the two rollups
		// nor DELETE on token_usage. Setting the flag from here grants nothing.
		//
		// The fold's own two bugs — the 5-minute aggregate summing the token
		// counts and not `estimated_cost_usd`, and neither fold matching on
		// `organization_id`, which is part of uk_token_usage_5min — moved into
		// the procedure already fixed. The schema's deferred conservation check is
		// what found them and is what keeps them found.
		var usageTables int
		if err := tx.Raw(`SELECT merge_legacy_user_usage(?, ?)`, legacyStr, jwtStr).
			Scan(&usageTables).Error; err != nil {
			return fmt.Errorf("merge the usage record: %w", err)
		}
		tablesUpdated += usageTables

		// ── 5. Soft-delete the legacy users row. Hard-delete would
		// orphan FKs from any concurrent writer that hadn't been
		// covered above (worst case, an unindexed column we didn't
		// know about); the deleted_at filter on every read scope
		// hides the row from the UI either way.
		resSoftDel := tx.Exec(`UPDATE users SET deleted_at = NOW() WHERE id = ?`, legacyID)
		if resSoftDel.Error != nil {
			return fmt.Errorf("soft-delete legacy user: %w", resSoftDel.Error)
		}
		tablesUpdated++

		return nil
	})

	detail.TablesUpdated = tablesUpdated
	return detail, err
}
