package insightlinkrepo

import (
	"reflect"
	"testing"
)

// The profile probe's classifier runs without a database: it must attribute
// the reconciler's statement shapes to the right class and tables.
func TestP5LinkProbeClassifiesReconcilerStatements(t *testing.T) {
	cases := []struct {
		name             string
		sql              string
		writes, mentions []string
	}{
		{"unlinked read", `SELECT tu.id, tu.created_at FROM token_usage tu
 LEFT JOIN session_usage_links l ON l.token_usage_id = tu.id
 WHERE tu.organization_id IN (SELECT o.id FROM organizations o WHERE true)`, nil, []string{"token_usage", "session_usage_links", "organizations"}},
		{"column name is not the table", `SELECT token_usage_id FROM session_usage_links`, nil, []string{"session_usage_links"}},
		{"session upsert", `INSERT INTO client_sessions (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET
  started_at = LEAST(client_sessions.started_at, EXCLUDED.started_at), updated_at = now()`, []string{"client_sessions"}, []string{"client_sessions"}},
		{"link upsert", `INSERT INTO session_usage_links (token_usage_id) SELECT * FROM unnest($1::bigint[]) ON CONFLICT (token_usage_id) DO UPDATE SET tier = EXCLUDED.tier`,
			[]string{"session_usage_links"}, []string{"session_usage_links"}},
		{"rollup CTE update", `WITH agg AS (SELECT l.session_row_id FROM session_usage_links l JOIN token_usage tu ON tu.id = l.token_usage_id)
 UPDATE client_sessions cs SET metered_requests = a.requests FROM agg a`, []string{"client_sessions"}, []string{"token_usage", "session_usage_links", "client_sessions"}},
		{"sweep CTE delete via scan", `WITH gone AS (DELETE FROM session_usage_links WHERE usage_created_at < $1 RETURNING session_row_id)
 SELECT COALESCE(session_row_id, '') FROM gone`, []string{"session_usage_links"}, []string{"session_usage_links"}},
		{"drop empty api rows", `DELETE FROM client_sessions cs WHERE NOT EXISTS (SELECT 1 FROM session_usage_links l WHERE l.session_row_id = cs.id)`,
			[]string{"client_sessions"}, []string{"session_usage_links", "client_sessions"}},
		{"request matches", `SELECT c.id FROM unnest($1) c JOIN LATERAL (SELECT 1 FROM client_telemetry_events e) m ON true JOIN client_sessions cs ON cs.id = m.x`,
			nil, []string{"client_sessions", "client_telemetry_events"}},
	}
	for _, tc := range cases {
		writes, mentions := p5LinkClassify(tc.sql)
		if !reflect.DeepEqual(writes, tc.writes) || !reflect.DeepEqual(mentions, tc.mentions) {
			t.Errorf("%s: writes %v mentions %v; want %v %v", tc.name, writes, mentions, tc.writes, tc.mentions)
		}
	}
}
