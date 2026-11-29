package migrationtest

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// seedOrg inserts one organization and returns its id.
func seedOrg(t *testing.T, h *Harness, publicID, slug string, ownerID *int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, h.DB.QueryRow(`
INSERT INTO organizations (public_id, name, slug, is_default, allowed_email_domains, enabled_features, owner_id, created_at, updated_at)
VALUES ($1, 'Seed', $2, false, '[]'::jsonb, '{}'::jsonb, $3, now(), now()) RETURNING id`,
		publicID, slug, ownerID).Scan(&id))
	return id
}

func seedUser(t *testing.T, h *Harness, subject string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, h.DB.QueryRow(`
INSERT INTO users (issuer, subject, email, created_at, updated_at)
VALUES ('test', $1::text, $1::text || '@example.com', now(), now()) RETURNING id`, subject).Scan(&id))
	return id
}

func seedMember(t *testing.T, h *Harness, orgID, userID int64, role string) {
	t.Helper()
	h.Exec(t, `INSERT INTO organization_members (public_id, organization_id, user_id, role)
VALUES ('mem_' || $1::bigint::text || '_' || $2::bigint::text, $1::bigint, $2::bigint, $3::text)`, orgID, userID, role)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
