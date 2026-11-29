package postgres

import "strings"

// attributedTeamSQL is the ONE expression that answers "which team do requests
// through this key attribute to right now". It is used verbatim by
// ValidateAPIKey (where the answer travels into the delegation claim) and by
// apiKeyColumns (where the same answer is reported back to the owner as
// attributed_team_id), so a key listing can never disagree with what the
// gateway will do on the next request.
//
// An explicit default_team_id (chosen at creation, immutable) always wins. A
// personal inference key minted WITHOUT one — every key that existed before
// team selection was offered — derives its team on every read: the owner's
// lowest-numbered team in the key's OWN organization, under exactly the
// membership predicates defaultTeamMembershipQuery applies to an explicit
// team. Read-side only: nothing is written back to api_keys, so the
// immutability trigger never fires and no live key has to be reissued.
//
// Scoped to the key's organization_id, never the active-org fallback: a user
// on teams in two orgs must not have an org-A key attributed to an org-B team.
// ORDER BY scope_id makes the pick deterministic across requests.
//
// Eligibility mirrors ck_api_keys_default_team so a derived team is applied
// only where an explicit one could have been stored: personal, no service
// account, no container team, bound to an org with a payer, inference class.
//
// Semantics differ from the explicit path on purpose: losing the derived team
// MOVES attribution (to the next team, or to unattributed) rather than
// refusing the key, because nothing was ever promised — ValidateAPIKey's
// live-authority CASE stays keyed on default_team_id, so derivation can never
// produce ErrDefaultTeamUnavailable.
//
// ONLY FOR KEYS THAT PREDATE THE QUESTION. Every creation path now asks for a
// team, and "no team attribution" is one of the answers, so on a key minted
// after rbac_meta.team_derivation_cutoff a NULL means the owner declined — and
// deriving anyway would override that. It is not merely a reporting choice
// being overridden: the team travels into the delegation claim, and core
// selects team rate-limit buckets and shared team budgets from it, so a
// declined team would opt the key into an allocation it can be throttled by.
// A NULL cutoff disables the check, which is the behaviour before the cutoff existed.
//
// alias is the name the api_keys row goes by in the enclosing statement
// ("k" in ValidateAPIKey, "api_keys" in the shared projection, which is also
// what an unaliased INSERT/UPDATE ... RETURNING resolves).
func attributedTeamSQL(alias string) string {
	// An agent key's container team (immutable) comes first: it is
	// the team that owns the agent, and the only team such a key can have.
	return strings.ReplaceAll(`COALESCE(K.team_id, K.default_team_id,
    CASE WHEN K.user_id IS NOT NULL AND K.service_account_id IS NULL AND K.team_id IS NULL
              AND K.organization_id IS NOT NULL AND K.organization_id <> 0
              AND K.kind = 'inference' AND K.billing_subject_id IS NOT NULL
              AND K.created_at < COALESCE(
                    (SELECT team_derivation_cutoff FROM rbac_meta WHERE id = 1),
                    'infinity'::timestamptz) THEN (
      SELECT a.scope_id FROM rbac_assignments a
      JOIN memberships m ON m.user_id = K.user_id AND m.organization_id = K.organization_id
      JOIN organizations o ON o.id = m.organization_id
      WHERE a.principal_kind = 'user' AND a.principal_id = K.user_id::text
        AND a.scope_kind = 'team' AND a.organization_id = K.organization_id
        AND (a.expires_at IS NULL OR a.expires_at > now())
        AND m.status = 'active' AND m.deleted_at IS NULL
        AND o.archived_at IS NULL AND o.deleted_at IS NULL
        AND EXISTS (SELECT 1 FROM rbac_role_grants g JOIN rbac_permission_catalog p ON p.id = g.permission_id
                    WHERE g.role_id = a.role_id AND p.name = 'team.view')
      ORDER BY a.scope_id ASC
      LIMIT 1) END,
    0)`, "K.", alias+".")
}
